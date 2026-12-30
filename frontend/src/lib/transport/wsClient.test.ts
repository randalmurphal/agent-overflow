// Tests drive a hand-rolled MockWebSocket through the WSClient state
// machine. We avoid pulling in `ws` or any other npm package — the fake
// is small enough that adding a dependency would cost more than it
// saves. It lives in src/test/helpers/mockWebSocket.ts, because
// stepUp.test.ts drives the same client through it.
//
// Coverage matrix:
//   - first connect lazily on call/subscribe; subsequent calls share it
//   - RPC round-trip (success + server error); all FrameError codes
//   - subscribe receives event frames and dispatches; unsubscribe stops
//   - disconnect rejects pending RPCs with DisconnectedError
//   - reconnect re-sends the replay frame with lastSeqByChannel
//   - gap event fires both console.warn and the synthetic
//     transport:gap channel; a gap marker is a resync instruction, so
//     its seq is adopted in BOTH directions and never dedup-dropped
//     (the restarted-backend case answers an above-head cursor with a
//     LOWER seq)
//   - mid-connection drop detection: a forward seq skip on a channel
//     already seen on THIS connection fires the same synthetic
//     transport:gap and still delivers the carried event. Contiguous
//     seqs, a channel's first event, a dedup-dropped duplicate, and an
//     explicit gap:true frame do not fire it; the batch path detects
//     too; a post-reconnect jump does NOT (Replay is the authority
//     across a connection boundary)
//   - exponential backoff: second reconnect waits >first delay
//   - backoff resets on stability (BACKOFF_RESET_AFTER_MS), not on
//     open — an accept-then-close server keeps climbing the ladder
//   - refused bootstrap credential latches the TERMINAL 'unauthorized'
//     state on a session that can't re-mint a token (non-loopback
//     origin, or a manifest that said remote): the ladder stops, RPCs
//     are refused locally, a manual retry un-latches and a repeat
//     refusal re-latches. A loopback session, a 1005 relay teardown,
//     and a network-down loop all keep the ordinary retry behavior.
//   - the OTHER terminal state, 'pairing-required': a page whose socket
//     would arrive off-host while it holds no paired session latches
//     before dialing, and pairing un-latches it. A paired networked
//     page and every loopback page are unaffected.
//   - backoff collapse: an RPC / page resume / triggerReconnect fires a
//     queued backoff attempt immediately; the RPC path is rate-floored
//     (one attempt per RECONNECT_INITIAL_MS); resume-while-hidden no-ops
//   - triggerReconnect: settles the scheduled promise for queued
//     awaiters; no-ops while an attempt is in flight
//   - stale-socket watchdog: force-close after the traffic threshold,
//     armed per-connection by the first ping frame (version-skew guard,
//     reset across sockets); heartbeats keep the socket alive; remote
//     backends with in-flight RPCs are exempt mid-transfer
//   - a retired socket's listeners leave with it, so its late events
//     can't clobber the live connection
//   - backoff caps: local vs remote ceiling, sticky across bootstrap
//     invalidation
//   - bootstrap cache invalidated every 2 consecutive pre-open failures
//   - outage diagnostics: one summary line per outage on reconnect
//   - bootstrap fetch validation: 404, malformed JSON, missing fields,
//     non-ws scheme
//   - close() during pending reconnect cancels the timer
//   - subscriber-throw isolation; unsubscribe-during-dispatch
//   - send-throw fails the matching pending RPC
//   - wire pacing: at most MAX_WIRE_RPCS written and unanswered per
//     socket, FIFO drain on reply, and queued calls settled on timeout,
//     transient and terminal close, close() and session-ended; the cap
//     stays below the server's DefaultMaxConcurrentRPCs
//   - a restart replay emits one transport:gap per channel
//   - forward tolerance (the future-dialect fixture): unknown frame
//     types, unknown event channels, unknown fields on known frames and
//     unaddressable shapes all counted rather than thrown on, with the
//     known traffic still delivered in full and the console silent; the
//     replay cursor stays free of the mis-shaped entries that would
//     otherwise break gap recovery for the session; the per-kind tally
//     is capped against a peer naming a new type every frame
//   - the zero-seeded notification:activated cursor (the cold-launch
//     mechanism) is asked for only by a session that is local in both
//     senses; a remote session omits it, writes no checkpoint, and still
//     replays what it actually missed across a reconnect

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { isPassiveConnectionFailure } from './passiveReadFailure';
import { BootstrapRejectedError } from './bootstrap';
import {
  BACKOFF_RESET_AFTER_MS,
  BOOTSTRAP_INVALIDATE_AFTER_FAILURES,
  createWSClient,
  DisconnectedError,
  DORMANT_AFTER_MS,
  DORMANT_PROBE_JITTER_MS,
  DORMANT_PROBE_MS,
  MAX_PENDING_RPCS,
  MAX_REPLAY_CHANNELS,
  MAX_WIRE_RPCS,
  MAX_WATCH_THREADS,
  RECONNECT_INITIAL_MS,
  RECONNECT_MAX_LOCAL_MS,
  RECONNECT_MAX_REMOTE_MS,
  REPLAY_TIMEOUT_MS,
  RETRY_ON_TRANSIENT_CLOSE,
  RPC_TIMEOUT_MS,
  SESSION_RENEWAL_CHECK_INTERVAL_MS,
  SLEEP_GAP_THRESHOLD_MS,
  SLEEP_WATCH_INTERVAL_MS,
  STALE_TRAFFIC_THRESHOLD_MS,
  STALE_CHECK_INTERVAL_MS,
  TransportError,
  transportGapChannel,
  rpcWaitMs,
  type TransportStatusSnapshot,
  UNREACHABLE_SETTLE_MS,
} from './wsClient';
import { DEFAULT_METHOD_BUDGET_MS, METHOD_ANSWER_MARGIN_MS, METHOD_BUDGETS_MS } from './methodRoutes';
import { grantedScopes, hasScope } from './scopes';
import { getConnectionId, getDeviceId } from './clientIdentity';
import { clearPairedSession, hasPairedSession, pairedSessionHeaders, redeemPairing } from './deviceSession';

// The fake socket, the constructor cast and the microtask flush live in
// src/test/helpers/mockWebSocket.ts: the step-up interception suite
// drives the same client through the same fake, and two copies would be
// two answers to what the client sends.
import { FakeCtor, flushMicrotasks, MockWebSocket } from '../../test/helpers/mockWebSocket';
import { setHomeEndpoint } from './homeEndpoint';
import { DamagedTrustError } from '../native/networkTrust';
import { MAX_REPLAY_BUFFER_CHARS, ReplayBuffer } from './replayBuffer';
import { collectGarbage } from '../../test/helpers/gc';
import { installDispatchRefusalWording, setDispatchRefusalDiagnosticsSink, UNREADABLE_SENTENCE } from './dispatchRefusal';
import wsClientSource from './wsClient.ts?raw';
import { disconnectSentence, installComputerNamer } from './disconnectWording';
import { errString } from '../utils/errors';
import { userFacingError } from '../utils/userFacingError';
import { SERVER_MAX_CONCURRENT_RPCS } from '../generated/transportConstants';

const bootstrap = async () => ({ wsUrl: 'ws://example/ws', token: 'test-token' });

describe('WSClient', () => {
  beforeEach(() => {
    MockWebSocket.reset();
    sessionStorage.clear();
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('connects lazily and reuses the connection across calls', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    expect(MockWebSocket.instances).toHaveLength(0);

    const p1 = client.callByID(123, ['arg']);
    await flushMicrotasks();
    expect(MockWebSocket.instances).toHaveLength(1);

    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    // Replay frame sent on open, then the RPC frame.
    expect(ws.sent[0]).toEqual({
      type: 'replay',
      lastSeqByChannel: { 'notification:activated': 0 },
    });
    expect(ws.sent[1]).toMatchObject({ type: 'rpc', methodId: 123, params: ['arg'] });
    const rpcId = ws.sent[1]!.id as string;
    ws.pushFrame({ type: 'rpc', id: rpcId, result: 'ok' });
    await expect(p1).resolves.toBe('ok');

    // Second call reuses the open socket.
    const p2 = client.callByName('Foo', [42]);
    await flushMicrotasks();
    expect(MockWebSocket.instances).toHaveLength(1);
    const rpc2Id = ws.sent[2]!.id as string;
    expect(ws.sent[2]).toMatchObject({ type: 'rpc', method: 'Foo', params: [42] });
    ws.pushFrame({ type: 'rpc', id: rpc2Id, result: 'two' });
    await expect(p2).resolves.toBe('two');

    client.close();
  });

  it('attaches an explicit step-up token only to the retried call and passes backend to wants', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap, backend: 'remote-b' });
    const seenBackends: Array<string | undefined> = [];
    client.installStepUpProver({
      wants: (err, backend) => {
        seenBackends.push(backend);
        return err instanceof TransportError && err.code === 'step_up_required';
      },
      prove: async () => 'one-shot',
    });

    const first = client.callByName('Armed', []);
    const second = client.callByName('Later', []);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    const initial = ws.sent.filter((f) => f.type === 'rpc');
    expect(initial.map((f) => f.method)).toEqual(['Armed', 'Later']);
    expect(initial.map((f) => f.stepUpToken)).toEqual([undefined, undefined]);

    // Refuse Armed with step_up_required so retryUnderProof attaches 'one-shot'
    // explicitly to Armed's retry frame and never to Later or a subsequent call.
    ws.pushFrame({
      type: 'rpc',
      id: initial[0]!.id,
      error: { code: 'step_up_required', message: 'step up' },
    });
    await vi.waitFor(() => expect(ws.sent.filter((f) => f.type === 'rpc')).toHaveLength(3));
    const afterRetry = client.callByName('Subsequent', []);
    await flushMicrotasks();

    const rpcs = ws.sent.filter((f) => f.type === 'rpc');
    expect(rpcs.map((f) => f.method)).toEqual(['Armed', 'Later', 'Armed', 'Subsequent']);
    expect(rpcs.map((f) => f.stepUpToken)).toEqual([undefined, undefined, 'one-shot', undefined]);
    expect(seenBackends).toEqual(['remote-b']);

    ws.pushFrame({ type: 'rpc', id: rpcs[1]!.id, result: 'later-ok' });
    ws.pushFrame({ type: 'rpc', id: rpcs[2]!.id, result: 'armed-ok' });
    ws.pushFrame({ type: 'rpc', id: rpcs[3]!.id, result: 'sub-ok' });
    await expect(first).resolves.toBe('armed-ok');
    await expect(second).resolves.toBe('later-ok');
    await expect(afterRetry).resolves.toBe('sub-ok');

    client.close();
  });

  it('recovers an open responsive socket after its session ends', async () => {
    vi.useFakeTimers();
    const fetchBootstrap = vi.fn(bootstrap);
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap: fetchBootstrap });
    const p = client.callByID(7, []);
    const caught = p.catch((err: unknown) => err);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    ws.pushFrame({ type: 'replay' });
    ws.pushFrame({ type: 'ping' });
    const id = ws.sent.find((frame) => frame.type === 'rpc')!.id as string;
    ws.pushFrame({ type: 'rpc', id, error: { code: 'auth_failed', reason: 'expired_session', message: 'not authorized' } });
    expect(client.getStatus().status).toBe('connected');
    expect(await caught).toMatchObject({ message: 'This session has expired.' });
    ws.pushFrame({ type: 'session-ended', error: { code: 'auth_failed', reason: 'expired_session', message: 'not authorized' } });
    expect(client.getStatus().status).not.toBe('connected');
    expect(await caught).toBeInstanceOf(Error);
    await vi.advanceTimersByTimeAsync(2000);
    await flushMicrotasks();
    expect(fetchBootstrap).toHaveBeenCalledTimes(2);
    expect(MockWebSocket.instances).toHaveLength(2);
    const next = MockWebSocket.instances[1]!;
    next.acceptOpen();
    await flushMicrotasks();
    next.pushFrame({ type: 'replay' });
    expect(next.sent.filter((frame) => frame.type === 'rpc')).toHaveLength(0);
    expect(client.getStatus().status).toBe('connected');
    client.close();
  });

  it('rejects with TransportError on a server-side FrameError', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const p = client.callByID(7, []);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    const id = ws.sent[1]!.id as string;
    ws.pushFrame({ type: 'rpc', id, error: {
      code: 'bad_params', message: UNREADABLE_SENTENCE,
      dispatch: { refusal: 'unreadable', method: 'Seven', problem: 'expected 0 arguments, got 1' },
    } });
    let caught: unknown;
    try {
      await p;
    } catch (err) {
      caught = err;
    }
    expect(caught).toBeInstanceOf(TransportError);
    expect((caught as TransportError).code).toBe('bad_params');
    // The dispatcher's marked refusal reads as its sentence, and what did
    // not fit is the cause (./dispatchRefusal.ts).
    installDispatchRefusalWording(null);
    expect((caught as TransportError).dispatchRefusal).toBe('unreadable');
    expect((caught as TransportError).message).toBe(UNREADABLE_SENTENCE);
    expect((caught as TransportError).cause).toBe('Seven: expected 0 arguments, got 1');

    client.close();
  });

  // Settling the call cannot depend on presentation: the pending entry and
  // its timer are gone before the rejection is built.
  it('rejects a refused call when both the wording and its diagnostics throw', async () => {
    installDispatchRefusalWording({
      capture: () => { throw new Error('capture broke'); },
      word: () => { throw new Error('wording broke'); },
    });
    setDispatchRefusalDiagnosticsSink(() => { throw new Error('sink broke'); });
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      const p = client.callByID(7, []);
      await flushMicrotasks();
      const ws = MockWebSocket.instances[0]!;
      ws.acceptOpen();
      await flushMicrotasks();
      const id = ws.sent[1]!.id as string;
      ws.pushFrame({ type: 'rpc', id, error: { code: 'bad_params', message: UNREADABLE_SENTENCE, dispatch: { refusal: 'unreadable', method: 'Seven', problem: 'expected 1 arguments, got 2' } } });
      const caught = await p.then(() => null, (err: unknown) => err);
      expect(caught).toBeInstanceOf(TransportError);
      expect((caught as TransportError).message).toBe(UNREADABLE_SENTENCE);
      expect(consoleError).toHaveBeenCalledWith('transport: dispatch refusal wording failed', expect.any(Error), expect.any(Error));
      client.close();
    } finally {
      setDispatchRefusalDiagnosticsSink(null);
      consoleError.mockRestore();
    }
  });

  it('carries a scope refusal\u2019s capability name onto the rejection', async () => {
    // The missing capability rides a FIELD, because a method error\u2019s prose
    // is redacted for a non-loopback caller \u2014 exactly the caller that has to
    // explain why a surface is disabled. Losing it here leaves
    // ./scopeRefusal.ts nothing to say but the generic sentence.
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const p = client.callByID(9, []);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    const id = ws.sent[1]!.id as string;
    ws.pushFrame({
      type: 'rpc',
      id,
      error: { code: 'scope_required', message: 'not authorized', scope: 'git:operate' },
    });
    await expect(p).rejects.toMatchObject({ code: 'scope_required', scope: 'git:operate' });

    // An ordinary failure leaves the field alone, so a caller reading it
    // as "was this an authorization refusal" is never misled.
    const q = client.callByID(10, []);
    await flushMicrotasks();
    const nextId = ws.sent.at(-1)!.id as string;
    ws.pushFrame({ type: 'rpc', id: nextId, error: { code: 'method_error', message: 'boom' } });
    let caught: unknown;
    try {
      await q;
    } catch (err) {
      caught = err;
    }
    expect((caught as TransportError).scope).toBeUndefined();

    client.close();
  });

  it('carries a forge rate limit’s reserve and release onto the rejection, and only that code’s', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const p = client.callByID(9, []);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    ws.pushFrame({
      type: 'rpc',
      id: ws.sent[1]!.id as string,
      error: { code: 'forge_rate_limited', message: 'paused', reserve: true, resumeAt: '2026-10-21T08:30:00Z' },
    });
    await expect(p).rejects.toMatchObject({ code: 'forge_rate_limited', reserve: true, resumeAt: '2026-10-21T08:30:00Z' });

    const rejections: TransportError[] = [];
    for (const error of [
      { code: 'forge_rate_limited', message: 'reached', resumeAt: 'soon' },
      { code: 'forge_transient', message: 'down', reserve: true, resumeAt: '2026-10-21T08:30:00Z' },
    ]) {
      const q = client.callByID(10, []);
      await flushMicrotasks();
      ws.pushFrame({ type: 'rpc', id: ws.sent.at(-1)!.id as string, error });
      try {
        await q;
      } catch (err) {
        rejections.push(err as TransportError);
      }
    }
    // A release that is no time is dropped; another code carries neither.
    expect(rejections.map((err) => [err.reserve, err.resumeAt])).toEqual([[false, undefined], [undefined, undefined]]);
    client.close();
  });

  it.each(['thread_moved', 'thread_transfer_pending'])('preserves %s ownership on a lost-owner call', async (code) => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const promise = client.callByID(7, []);
    const rejected = expect(promise).rejects.toMatchObject({
      code, transfer: { operationId: 'transfer-1', backendId: 'computer-b' },
    });
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    const rpc = ws.sent.find((frame) => frame.type === 'rpc')!;
    ws.pushFrame({ type: 'rpc', id: rpc.id, error: {
      code, message: 'Conversation transfer',
      transfer: { operationId: 'transfer-1', backendId: 'computer-b' },
    } });
    await rejected;
    client.close();
  });

  it.each([
    ['background_agents_running', [{ launchItemId: 'a1' }]],
    ['method_error', undefined],
  ])('carries a refused stop\'s agents only on %s', async (code, want) => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const promise = client.callByID(7, []);
    let caught: unknown;
    const settled = promise.catch((err: unknown) => { caught = err; });
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    const rpc = ws.sent.find((frame) => frame.type === 'rpc')!;
    ws.pushFrame({ type: 'rpc', id: rpc.id, error: {
      code, message: 'Confirm to stop it.', backgroundAgents: [{ launchItemId: 'a1' }],
    } });
    await settled;
    expect(caught).toBeInstanceOf(TransportError);
    expect((caught as TransportError).code).toBe(code);
    expect((caught as TransportError).backgroundAgents).toEqual(want);
    client.close();
  });

  it('carries a failure detail past the message clamp and drops a malformed one', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const longLayer = `stored provider uuid "8e78401f-fbd1-42d9-8c13-719b6dea8c1a" is missing from session /home/u/${'x'.repeat(300)}.jsonl`;
    const good = client.callByID(7, []);
    const bad = client.callByID(8, []);
    const caught: unknown[] = [];
    const settled = Promise.all([good, bad].map((p) => p.catch((err: unknown) => { caught.push(err); })));
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    const [first, second] = ws.sent.filter((frame) => frame.type === 'rpc');
    ws.pushFrame({ type: 'rpc', id: first!.id, error: {
      code: 'method_error', message: `revert: ${longLayer}`,
      detail: { ref: 'rKVz', method: 'RevertConversationAndResendMessage', at: 1, chain: ['revert', longLayer, 7] },
    } });
    ws.pushFrame({ type: 'rpc', id: second!.id, error: {
      code: 'method_error', message: 'boom', detail: { ref: 42, method: 'X', at: 1 },
    } });
    await settled;
    const [withDetail, withoutDetail] = caught as TransportError[];
    expect(withDetail!.message.length).toBeLessThan(longLayer.length);
    expect(withDetail!.detail).toEqual({ ref: 'rKVz', method: 'RevertConversationAndResendMessage', at: 1, chain: ['revert', longLayer], backend: '' });
    expect(withoutDetail!.detail).toBeUndefined();
    client.close();
  });

  it('subscribe receives event frames and unsubscribe stops them', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const seen: unknown[] = [];
    const unsubscribe = client.subscribe('thread:updated', (data) => {
      seen.push(data);
    });

    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.pushFrame({ type: 'event', channel: 'thread:updated', seq: 1, data: { id: 'a' } });
    ws.pushFrame({ type: 'event', channel: 'thread:updated', seq: 2, data: { id: 'b' } });
    expect(seen).toEqual([{ id: 'a' }, { id: 'b' }]);

    unsubscribe();
    ws.pushFrame({ type: 'event', channel: 'thread:updated', seq: 3, data: { id: 'c' } });
    expect(seen).toHaveLength(2);

    client.close();
  });

  it('drops duplicate live/replay sequence numbers', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const seen: unknown[] = [];
    client.subscribe('notification:activated', (data) => seen.push(data));
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    ws.pushFrame({ type: 'replay' });

    const event = {
      type: 'event' as const,
      channel: 'notification:activated',
      seq: 1,
      data: { kind: 'thread', threadId: 'thread-1' },
    };
    ws.pushFrame(event);
    ws.pushFrame(event);

    expect(seen).toEqual([{ kind: 'thread', threadId: 'thread-1' }]);
    client.close();
  });

  it('persists the activation checkpoint across a page-level client reload', async () => {
    const firstClient = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    firstClient.subscribe('notification:activated', () => {});
    await flushMicrotasks();
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await flushMicrotasks();
    first.pushFrame({ type: 'replay' });
    first.pushFrame({
      type: 'event',
      channel: 'notification:activated',
      seq: 7,
      data: { kind: 'none' },
    });
    firstClient.close();

    const secondClient = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    secondClient.subscribe('notification:activated', () => {});
    await flushMicrotasks();
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await flushMicrotasks();

    expect(second.sent[0]).toEqual({
      type: 'replay',
      lastSeqByChannel: { 'notification:activated': 7 },
    });
    secondClient.close();
  });

  it('does not reuse an activation checkpoint from a different backend boot', async () => {
    sessionStorage.setItem(
      'ao:notification-activation-seq',
      JSON.stringify({ scope: 'old-token', seq: 7 }),
    );
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'ws://example/ws', token: 'new-token' }),
    });
    client.subscribe('notification:activated', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    expect(ws.sent[0]).toEqual({
      type: 'replay',
      lastSeqByChannel: { 'notification:activated': 0 },
    });
    client.close();
  });

  // The zero-seeded cursor asks the backend for the notification
  // channel's whole retained ring. That is right for the desktop window,
  // which a toast click can cold-launch before it has a socket, and wrong
  // for anything else: the queue on the other end OPENS every activation
  // it receives, so a phone attaching would have its pane walked through
  // every notification the desk has clicked since boot.
  it('does not ask for the activation ring when the manifest says the backend is remote', async () => {
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'ws://example/ws', token: 'test-token', remote: true }),
    });
    client.subscribe('notification:activated', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    expect(ws.sent[0]).toEqual({ type: 'replay', lastSeqByChannel: {} });
    client.close();
  });

  it('does not ask for the activation ring when the page itself is not loopback-served', async () => {
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap,
      loopbackOrigin: () => false,
    });
    client.subscribe('notification:activated', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    expect(ws.sent[0]).toEqual({ type: 'replay', lastSeqByChannel: {} });
    client.close();
  });

  it('leaves no activation checkpoint behind on a remote session', async () => {
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'ws://example/ws', token: 'test-token', remote: true }),
    });
    client.subscribe('notification:activated', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    ws.pushFrame({ type: 'replay' });
    ws.pushFrame({
      type: 'event',
      channel: 'notification:activated',
      seq: 3,
      data: { kind: 'none' },
    });

    // Nothing reads the checkpoint back on this session, so writing one
    // is a sessionStorage write per click that buys nothing.
    expect(sessionStorage.getItem('ao:notification-activation-seq')).toBeNull();
    client.close();
  });

  it('still replays what a remote session actually missed across a reconnect', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'ws://example/ws', token: 'test-token', remote: true }),
    });
    client.subscribe('notification:activated', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    first.pushFrame({ type: 'replay' });
    first.pushFrame({
      type: 'event',
      channel: 'notification:activated',
      seq: 5,
      data: { kind: 'none' },
    });

    first.triggerClose();
    await vi.advanceTimersByTimeAsync(125);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await flushMicrotasks();

    // Declining the cold-launch seed is not the same as opting out of
    // gap recovery: the ordinary cursor is still carried, so the session
    // asks for exactly the activations that happened while it was gone.
    expect(second.sent[0]).toEqual({
      type: 'replay',
      lastSeqByChannel: { 'notification:activated': 5 },
    });
    client.close();
  });

  it('marks frames drained out of the replay window, and only those', async () => {
    // A subscriber that converges state ignores this; one that INTERRUPTS a
    // person reads it, because "this just happened" and "this is what you
    // missed" call for different presentations
    // (stores/browserNotificationPresenter.svelte.ts).
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const seen: Array<{ id: string; replayed: boolean | undefined }> = [];
    client.subscribe('notification:send', (data, _seq, replayed) => {
      seen.push({ id: (data as { id: string }).id, replayed });
    });
    await vi.advanceTimersByTimeAsync(0);

    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    first.pushFrame({ type: 'replay' });
    // The first connection's frames are live: nothing was missed before a
    // socket existed, and the server replays no channel this client has no
    // cursor for.
    first.pushFrame({ type: 'event', channel: 'notification:send', seq: 1, data: { id: 'live-1' } });

    first.triggerClose();
    await vi.advanceTimersByTimeAsync(125);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await flushMicrotasks();

    // Buffered until the completion marker, then drained as replay.
    second.pushFrame({ type: 'event', channel: 'notification:send', seq: 2, data: { id: 'missed' } });
    expect(seen).toHaveLength(1);
    second.pushFrame({ type: 'replay' });
    // …and the flag is cleared again for everything after it.
    second.pushFrame({ type: 'event', channel: 'notification:send', seq: 3, data: { id: 'live-2' } });

    expect(seen).toEqual([
      { id: 'live-1', replayed: false },
      { id: 'missed', replayed: true },
      { id: 'live-2', replayed: false },
    ]);
    client.close();
  });

  it('orders a live activation that races ahead of replay completion', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const seen: string[] = [];
    client.subscribe('notification:activated', (data) => {
      seen.push((data as { threadId: string }).threadId);
    });
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.pushFrame({
      type: 'event',
      channel: 'notification:activated',
      seq: 2,
      data: { kind: 'thread', threadId: 'thread-2' },
    });
    ws.pushFrame({
      type: 'event',
      channel: 'notification:activated',
      seq: 1,
      data: { kind: 'thread', threadId: 'thread-1' },
    });
    expect(seen).toEqual([]);

    ws.pushFrame({ type: 'replay' });
    expect(seen).toEqual(['thread-1', 'thread-2']);
    client.close();
  });

  it('rejects pending RPCs with DisconnectedError on close', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const p = client.callByID(1, []);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.triggerClose();
    let caught: unknown;
    try {
      await p;
    } catch (err) {
      caught = err;
    }
    expect(caught).toBeInstanceOf(DisconnectedError);

    client.close();
  });

  it('rejects with the close code and reason preserved, not a bare "socket closed"', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const p = client.callByID(1, []);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.triggerClose(1012, 'backend restarting');
    let caught: unknown;
    try {
      await p;
    } catch (err) {
      caught = err;
    }
    const err = caught as DisconnectedError;
    expect(err).toBeInstanceOf(DisconnectedError);
    expect(err.closeCode).toBe(1012);
    expect(err.closeReason).toBe('backend restarting');
    // The message is what the ~150 sites that render a failure show: the
    // sentence naming the computer. The cause is the diagnostic, which
    // Details and logs carry.
    expect(err.message).toBe(disconnectSentence('lost', ''));
    expect(err.diagnostic).toContain('1012');
    expect(err.diagnostic).toContain('backend restarting');
    // Not terminal: the ladder is still running, so a store that
    // suspends on this edge will re-source on the next connect.
    expect(err.terminal).toBe(false);

    client.close();
  });

  it('carries the socket error that preceded the close as the rejection cause', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const p = client.callByID(1, []);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    // A socket-level failure arrives before the close on every engine
    // that reports one. 1006 is the same code for every abnormal end, so
    // this object is the only thing distinguishing them.
    const detail = new ErrorEvent('error', { message: 'TLS handshake failed' });
    ws.triggerError(detail);
    ws.triggerClose(1006);

    let caught: unknown;
    try {
      await p;
    } catch (err) {
      caught = err;
    }
    expect((caught as DisconnectedError).cause).toBe(detail);

    client.close();
  });

  it('clears a previous socket error so it cannot be blamed for the next close', async () => {
    vi.useFakeTimers();
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    client.subscribe('thread:updated', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    first.triggerError(new ErrorEvent('error', { message: 'first socket died' }));
    first.triggerClose(1006);

    await vi.advanceTimersByTimeAsync(300);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    const p = client.callByID(1, []);
    await vi.advanceTimersByTimeAsync(0);
    // Second socket dies cleanly, with no error event of its own.
    second.triggerClose(1001, 'going away');
    let caught: unknown;
    try {
      await p;
    } catch (err) {
      caught = err;
    }
    expect((caught as DisconnectedError).cause).toBeUndefined();
    expect((caught as DisconnectedError).closeReason).toBe('going away');

    client.close();
    vi.useRealTimers();
  });

  it('ships exactly the idempotent calls in the retry-on-transient-close allowlist', () => {
    // A tripwire, not a formality. The allowlist is the one place an RPC
    // can be re-sent without its caller knowing, and every entry trades a
    // lost answer for a possibly-duplicated action. THE RULE: a call is
    // admissible only when the backend is idempotent for it. Every entry
    // here is, because each carries a client-minted id (`sendId`, or a
    // shell command's `runId`) the backend answers a repeat from. Growing
    // this must be a reviewed decision that
    // also updates this expectation and the entry's `why`, never a quiet
    // append.
    expect(RETRY_ON_TRANSIENT_CLOSE.map((entry) => entry.methodId)).toEqual([
      3632185196, // SendMessageWithOptions
      1034543696, // RegisterQueueItem
      651196145, // RunThreadShellCommand
    ]);
    for (const entry of RETRY_ON_TRANSIENT_CLOSE) {
      expect(entry.why).toMatch(/sendId|runId/);
    }
  });

  it('re-sends the SAME sendId on the retry, from the retained frame', async () => {
    // The whole mechanism rests on this: the retry replays the frame that
    // was built once, so the backend sees one id twice and answers the
    // second from the first one's record. A retry that rebuilt its
    // arguments would mint a second id and start the turn twice — the
    // exact bug the allowlist exists to fix.
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const p = client.callByID(3632185196, ['thread-1', 'hello', { sendId: 'send-abc' }]);
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    const firstSent = first.sent.filter((f) => f.type === 'rpc');
    expect(firstSent).toHaveLength(1);
    first.triggerClose(1006);

    await vi.advanceTimersByTimeAsync(300);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    const retried = second.sent.filter((f) => f.type === 'rpc');
    expect(retried).toHaveLength(1);
    expect(retried[0]!.params).toEqual(firstSent[0]!.params);
    expect((retried[0]!.params as unknown[])[2]).toEqual({ sendId: 'send-abc' });

    // The backend, having already accepted the first frame, answers the
    // retry from its record — an ordinary success, not a second send.
    second.pushFrame({ type: 'rpc', id: retried[0]!.id as string, result: { id: 'thread-1' } });
    await expect(p).resolves.toEqual({ id: 'thread-1' });

    client.close();
    vi.useRealTimers();
  });

  it('does not retry an ordinary call across a transient close', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const p = client.callByID(1, []);
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    first.triggerClose(1006);

    await expect(p).rejects.toBeInstanceOf(DisconnectedError);
    await vi.advanceTimersByTimeAsync(300);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    // Only the replay handshake — the dead call was NOT re-sent.
    expect(second.sent.filter((f) => f.type === 'rpc')).toHaveLength(0);

    client.close();
    vi.useRealTimers();
  });

  it('re-sends an allowlisted call once after a transient close, and only once', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap,
      retryOnTransientClose: [{ methodId: 42, why: 'test seam' }],
    });

    const p = client.callByID(42, ['arg']);
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    const id = first.sent.find((f) => f.type === 'rpc')!.id as string;

    first.triggerClose(1006);
    await vi.advanceTimersByTimeAsync(300);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    // Re-sent under the SAME id: request ids are client-side bookkeeping,
    // so the caller's promise is still the one waiting on this answer.
    const resent = second.sent.filter((f) => f.type === 'rpc');
    expect(resent).toHaveLength(1);
    expect(resent[0]!.id).toBe(id);

    // The one retry is spent. A second close settles the call rather
    // than parking it again — otherwise a flapping link would keep a
    // caller waiting indefinitely on a call it believes is in flight.
    second.triggerClose(1006, 'flapped again');
    await expect(p).rejects.toMatchObject({ closeReason: 'flapped again' });

    client.close();
    vi.useRealTimers();
  });

  it('records the hello frame and answers capability questions from it', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    // Before any hello: no hello snapshot is known yet.
    expect(client.getHello()).toBeNull();

    const p = client.callByID(1, []);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.pushFrame({
      type: 'hello',
      protocolVersion: PROTOCOL_VERSION,
      capabilities: ['demo.feature'],
      backendId: 'backend-uuid-1',
      serverTimeMs: Date.now(),
    });

    expect(client.getHello()?.backendId).toBe('backend-uuid-1');
    expect(client.getHello()?.protocolVersion).toBe(PROTOCOL_VERSION);
    expect(client.getHello()?.capabilities).toEqual(['demo.feature']);

    const id = ws.sent.find((f) => f.type === 'rpc')!.id as string;
    ws.pushFrame({ type: 'rpc', id, result: 'ok' });
    await expect(p).resolves.toBe('ok');
    client.close();
  });

  it('keeps the hello answer across a reconnect and republishes only on change', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const seen: Array<string | null> = [];
    client.onHelloChange((hello) => seen.push(hello?.backendId ?? null));

    client.subscribe('thread:updated', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen(false);
    await vi.advanceTimersByTimeAsync(0);
    const hello = {
      type: 'hello',
      protocolVersion: PROTOCOL_VERSION,
      capabilities: ['demo.feature'],
      backendId: 'backend-uuid-1',
      serverTimeMs: Date.now(),
    };
    first.pushFrame(hello);

    first.triggerClose(1006);
    // The ladder is trying to reach the SAME backend, so the hello snapshot
    // must not flap to null for the length of an outage.
    expect(client.getHello()?.capabilities).toEqual(['demo.feature']);

    await vi.advanceTimersByTimeAsync(300);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen(false);
    await vi.advanceTimersByTimeAsync(0);
    // Same backend, same answer but a fresh clock: waking every consumer
    // for a few milliseconds of skew would turn a routine reconnect into
    // a re-render.
    second.pushFrame({ ...hello, serverTimeMs: Date.now() + 5 });
    expect(seen).toEqual([null, 'backend-uuid-1']);

    // A different backend IS a change, and must be published.
    second.pushFrame({ ...hello, backendId: 'backend-uuid-2' });
    expect(seen).toEqual([null, 'backend-uuid-1', 'backend-uuid-2']);

    // A same-build backend restart mints a new launchId; sameHello must treat
    // it as a real change so subscribers reset process-scoped revision epochs.
    const launchIds: Array<string | undefined> = [];
    client.onHelloChange((h) => launchIds.push(h?.launchId));
    second.pushFrame({ ...hello, backendId: 'backend-uuid-2', launchId: 'launch-1' });
    second.pushFrame({ ...hello, backendId: 'backend-uuid-2', launchId: 'launch-1', serverTimeMs: Date.now() + 20 });
    second.pushFrame({ ...hello, backendId: 'backend-uuid-2', launchId: 'launch-2' });
    expect(launchIds).toEqual(['', 'launch-1', 'launch-2']);

    client.close();
    vi.useRealTimers();
  });

  it('accepts a hello whose fields are the wrong shape, falling back neutrally', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('thread:updated', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    // A future backend may send shapes this build has never seen.
    // Half-understanding the frame beats rejecting it: refusing would
    // make an additive server change look like a backend with no
    // capabilities at all.
    ws.pushFrame({
      type: 'hello',
      protocolVersion: 'two',
      capabilities: [null, 'demo.feature', 7],
      backendId: 42,
      serverTimeMs: 'soon',
      unknownFutureField: { nested: true },
    });

    const hello = client.getHello()!;
    expect(hello.protocolVersion).toBe(0);
    expect(hello.capabilities).toEqual(['demo.feature']);
    expect(hello.backendId).toBe('');
    expect(hello.serverTimeMs).toBe(0);
    expect(hello.clockSkewMs).toBe(0);
    // A backend that says nothing about a bundle reads as "supplies
    // none", which is what a dev-server boot is and what every backend
    // older than the routes is.
    expect(hello.bundleId).toBe('');
    expect(hello.bundleVersion).toBe('');
    expect(hello.minShellBuild).toBe(0);
    expect(hello.shellBuild).toBe(0);

    client.close();
  });

  it('carries the bundle the backend serves, and neutralises a floor it cannot read', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('thread:updated', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.pushFrame({
      type: 'hello',
      protocolVersion: PROTOCOL_VERSION,
      capabilities: [],
      backendId: 'backend-uuid-1',
      serverTimeMs: Date.now(),
      bundleId: 'a'.repeat(64),
      bundleVersion: '0.0.14',
      minShellBuild: 2,
      shellBuild: 19,
    });
    expect(client.getHello()?.bundleId).toBe('a'.repeat(64));
    expect(client.getHello()?.bundleVersion).toBe('0.0.14');
    expect(client.getHello()?.minShellBuild).toBe(2);
    expect(client.getHello()?.shellBuild).toBe(19);

    // A floor is a whole number of builds. Anything else is unreadable,
    // and 0 — "no floor" — lets the shell decide on the id alone rather
    // than refusing an update it could probably run.
    ws.pushFrame({
      type: 'hello',
      protocolVersion: PROTOCOL_VERSION,
      capabilities: [],
      backendId: 'backend-uuid-1',
      serverTimeMs: Date.now(),
      bundleId: 'a'.repeat(64),
      bundleVersion: 7,
      minShellBuild: '2',
      shellBuild: 19.5,
    });
    expect(client.getHello()?.bundleVersion).toBe('');
    expect(client.getHello()?.minShellBuild).toBe(0);
    // An unreadable APK build offers nothing (lib/native/apkUpdate.ts).
    expect(client.getHello()?.shellBuild).toBe(0);

    client.close();
  });

  it('publishes a rebuilt bundle on the same backend as a change', async () => {
    // The one edge the shell's bundle sync is subscribed for: same
    // machine, same capabilities, new SPA. A change check that compared
    // identity alone would never wake it.
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const seen: string[] = [];
    client.onHelloChange((hello) => {
      if (hello) seen.push(hello.bundleId);
    });
    client.subscribe('thread:updated', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen(false);
    await flushMicrotasks();

    const hello = {
      type: 'hello',
      protocolVersion: PROTOCOL_VERSION,
      capabilities: [],
      backendId: 'backend-uuid-1',
      serverTimeMs: 1_000,
      bundleId: 'a'.repeat(64),
      bundleVersion: '0.0.14',
      minShellBuild: 1,
    };
    ws.pushFrame(hello);
    ws.pushFrame({ ...hello, serverTimeMs: 2_000 });
    ws.pushFrame({ ...hello, bundleId: 'b'.repeat(64), bundleVersion: '0.0.15' });
    expect(seen).toEqual(['a'.repeat(64), 'b'.repeat(64)]);
    // A newly advertised APK build is a change the phone's APK offer reads.
    ws.pushFrame({ ...hello, bundleId: 'b'.repeat(64), bundleVersion: '0.0.15', shellBuild: 20 });
    expect(seen).toEqual(['a'.repeat(64), 'b'.repeat(64), 'b'.repeat(64)]);

    client.close();
  });

  it('carries the boot phases the backend reports failed and publishes a change in them', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const seen: string[][] = [];
    client.onHelloChange((hello) => {
      if (hello) seen.push((hello.bootFailures ?? []).map((failure) => failure.phase));
    });
    client.subscribe('thread:updated', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen(false);
    await flushMicrotasks();

    const failed = { phase: 'app.recover_crashed_turns', detail: 'Settling interrupted turns', error: 'database is locked' };
    const hello = { type: 'hello', protocolVersion: PROTOCOL_VERSION, capabilities: [], backendId: 'backend-uuid-1', serverTimeMs: 1_000 };
    ws.pushFrame(hello);
    expect(client.getHello()?.bootFailures).toEqual([]);
    ws.pushFrame({ ...hello, bootFailures: [failed, 'not a failure'] });
    expect(client.getHello()?.bootFailures).toEqual([failed]);
    ws.pushFrame({ ...hello, serverTimeMs: 2_000, bootFailures: [{ ...failed }] });
    ws.pushFrame({ ...hello, bootFailures: [{ ...failed, error: 'disk I/O error' }] });
    ws.pushFrame(hello);
    expect(seen).toEqual([[], ['app.recover_crashed_turns'], ['app.recover_crashed_turns'], []]);

    client.close();
  });

  it('carries validated hello routes and publishes a change when they change', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const seen: string[][] = [];
    client.onHelloChange((hello) => {
      if (hello) seen.push((hello.routes ?? []).map((route) => route.endpoint));
    });
    client.subscribe('thread:updated', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen(false);
    await flushMicrotasks();

    const hello = { type: 'hello', protocolVersion: PROTOCOL_VERSION, capabilities: [], backendId: 'backend-uuid-1', serverTimeMs: 1_000 };
    ws.pushFrame(hello);
    expect(client.getHello()?.routes).toEqual([]);
    ws.pushFrame({
      ...hello,
      routes: [
        { endpoint: 'https://desk.tail.ts.net/' },
        { endpoint: 'http://192.168.1.5:3000' },
        { endpoint: 'not a url' },
      ],
    });
    expect(client.getHello()?.routes).toEqual([{ endpoint: 'https://desk.tail.ts.net' }]);
    // Identical routes with only clock bump do not re-emit.
    ws.pushFrame({ ...hello, serverTimeMs: 2_000, routes: [{ endpoint: 'https://desk.tail.ts.net' }] });
    ws.pushFrame({ ...hello, routes: [{ endpoint: 'https://desk2.tail.ts.net' }] });
    expect(seen).toEqual([[], ['https://desk.tail.ts.net'], ['https://desk2.tail.ts.net']]);

    client.close();
  });

  // The future-dialect fixture (docs/specs/remote-access.md §9).
  //
  // The swap window — an old bundle live against a just-updated backend
  // for minutes — is a normal operating state. This drives a recorded
  // stream salted with everything the NEXT dialect could plausibly add
  // and asserts the client keeps working: unknown frame types, unknown
  // event channels, unknown fields on frames it does know, and shapes it
  // cannot address at all. Nothing may throw, nothing may reach the
  // error console, and no known-frame handling may be disturbed.
  it('runs normally against a future dialect, and reports zero errors', async () => {
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {});
    const consoleWarn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    vi.spyOn(console, 'debug').mockImplementation(() => {});

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const known: unknown[] = [];
    const futureChannel: unknown[] = [];
    client.subscribe('thread:updated', (data) => known.push(data));
    client.subscribe('future:channel', (data) => futureChannel.push(data));

    const p = client.callByID(1, []);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    const id = ws.sent.find((f) => f.type === 'rpc')!.id as string;

    // A hello carrying additive fields this build has never seen (within the
    // same wire protocol), alongside the ones it has.
    ws.pushFrame({
      type: 'hello',
      protocolVersion: PROTOCOL_VERSION,
      capabilities: ['demo.feature'],
      backendId: 'backend-uuid-1',
      serverTimeMs: Date.now(),
      bundleId: 'a'.repeat(64),
      bundleVersion: '0.0.14',
      minShellBuild: 1,
      negotiatedCiphers: ['x'],
      leaseTtlMs: 30_000,
      bundleSignature: { alg: 'future', sig: 'x' },
    });

    // Frame types from a dialect that does not exist yet.
    ws.pushFrame({ type: 'lease', scopes: ['threads:read'], ttlMs: 30_000 });
    ws.pushFrame({ type: 'push-token-request', nonce: 'abc' });
    ws.pushFrame({ type: 'hello-again', protocolVersion: 3 });

    // A known frame with unknown fields, and a known event on a channel
    // this build never registered.
    ws.pushFrame({
      type: 'event',
      channel: 'thread:updated',
      seq: 1,
      data: { id: 't1' },
      deviceId: 'device-9',
      originScope: 'threads:write',
    });
    ws.pushFrame({ type: 'event', channel: 'future:channel', seq: 1, data: { future: true } });
    ws.pushFrame({ type: 'event', channel: 'nobody:listens', seq: 1, data: null });

    // A batch mixing a known event with one on an unknown channel, plus
    // an entry shape this build cannot address at all. The known event
    // must still arrive — dropping a prefix or a suffix would leave the
    // seq cursor lying about what was delivered.
    ws.pushFrame({
      type: 'batch',
      events: [
        { channel: 'thread:updated', seq: 2, data: { id: 't2' }, replicaEpoch: 4 },
        { channel: 'future:channel', seq: 2, data: { future: true } },
        { channel: 42, seq: 'soon', data: null },
      ],
      coalescedFrom: 3,
    });

    // Shapes that are not frames at all.
    ws.pushRawText('not json at all');
    ws.pushFrame(null);
    ws.pushFrame([1, 2, 3]);
    ws.pushFrame({ id: 'no-type-field' });

    // The RPC still completes across all of it.
    ws.pushFrame({ type: 'rpc', id, result: 'ok' });
    await expect(p).resolves.toBe('ok');

    // Known traffic was delivered in full, including the batch entries
    // on either side of the unaddressable one.
    expect(known).toEqual([{ id: 't1' }, { id: 't2' }]);
    expect(futureChannel).toEqual([{ future: true }, { future: true }]);
    // Unknown fields did not disturb the hello this build understands,
    // the bundle fields included — a shell in the swap window has to
    // keep being able to see the bundle that would end it.
    expect(client.getHello()?.backendId).toBe('backend-uuid-1');
    expect(client.getHello()?.bundleId).toBe('a'.repeat(64));
    expect(client.getHello()?.minShellBuild).toBe(1);
    expect(client.getHello()?.capabilities).toEqual(['demo.feature']);

    // Everything unaddressable was COUNTED, never thrown on.
    const stats = client.getUnknownInputStats();
    expect(stats.kinds).toMatchObject({
      lease: 1,
      'push-token-request': 1,
      'hello-again': 1,
      'event-shape': 1,
      unparseable: 1,
      'non-object': 2, // null and the array
      untyped: 1,
    });
    expect(stats.total).toBe(8);

    // Zero errors, and no per-frame warn spam either: a routine version
    // skew must not fill the console.
    expect(consoleError).not.toHaveBeenCalled();
    expect(consoleWarn).not.toHaveBeenCalled();

    // And the client is still usable afterwards — the point of the whole
    // exercise is that the swap window is survivable, not merely quiet.
    const after = client.callByID(2, []);
    await flushMicrotasks();
    const secondId = ws.sent.filter((f) => f.type === 'rpc')[1]!.id as string;
    ws.pushFrame({ type: 'rpc', id: secondId, result: 'still working' });
    await expect(after).resolves.toBe('still working');

    client.close();
  });

  it('keeps the replay cursor clean when a future dialect sends an event it cannot address', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'debug').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('thread:updated', () => {});

    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    first.pushFrame({ type: 'event', channel: 'thread:updated', seq: 4, data: null });
    // Channel and seq of a shape this build cannot read. Before the
    // ingest check these landed in the cursor map as key "undefined" with
    // a NaN seq, which serialized into the next replay request as
    // {"undefined": null} — a map[string]uint64 decode failure that made
    // the server refuse the WHOLE replay, costing the client its gap
    // recovery for the rest of the session.
    first.pushFrame({ type: 'event', seq: 5, data: null });
    first.pushFrame({ type: 'event', channel: 'thread:updated', seq: 'later', data: null });

    first.triggerClose(1006);
    // Drain the reconnect timer (Math.random=0.5, attempt=0 -> 125ms).
    await vi.advanceTimersByTimeAsync(125);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await flushMicrotasks();

    const replay = second.sent.find((f) => f.type === 'replay')!;
    const cursors = replay.lastSeqByChannel as Record<string, unknown>;
    expect(cursors['thread:updated']).toBe(4);
    for (const [channel, seq] of Object.entries(cursors)) {
      expect(typeof channel).toBe('string');
      expect(channel).not.toBe('undefined');
      expect(Number.isSafeInteger(seq)).toBe(true);
    }

    client.close();
  });

  it('bounds the unknown-kind tally against a peer naming a new frame type every frame', async () => {
    vi.spyOn(console, 'debug').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('thread:updated', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    for (let i = 0; i < 200; i += 1) {
      ws.pushFrame({ type: `future-type-${i}` });
    }

    const stats = client.getUnknownInputStats();
    // Every frame counted, but the per-kind breakdown is capped so the
    // map cannot be grown without limit by the peer.
    expect(stats.total).toBe(200);
    expect(Object.keys(stats.kinds).length).toBeLessThanOrEqual(8);

    client.close();
  });

  it('re-sends replay frame on reconnect with lastSeqByChannel', async () => {
    vi.useFakeTimers();
    // Stub Math.random so the jitter delay is deterministic. Initial
    // backoff is 250ms * 2^0 = 250; pick 0.5 so delay = 125. We just
    // need a value < the backoff cap and >0 so the timer actually fires.
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    client.subscribe('thread:updated', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    first.pushFrame({ type: 'event', channel: 'thread:updated', seq: 7, data: { id: 'x' } });
    first.pushFrame({ type: 'event', channel: 'other:channel', seq: 3, data: { v: 1 } });

    first.triggerClose();
    // Drain the reconnect timer (Math.random=0.5, attempt=0 -> 125ms).
    await vi.advanceTimersByTimeAsync(125);

    expect(MockWebSocket.instances).toHaveLength(2);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await flushMicrotasks();

    expect(second.sent[0]).toEqual({
      type: 'replay',
      lastSeqByChannel: {
        'notification:activated': 0,
        'thread:updated': 7,
        'other:channel': 3,
      },
    });

    client.close();
  });

  it.each([
    ['launch-b', true],
    ['launch-a', false],
    [undefined, false],
  ])('scopes replay cursors across reconnect to %s', async (nextLaunch, restarted) => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    let launchId: string | undefined = 'launch-a';
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ ...(await bootstrap()), launchId }),
    });
    const items: unknown[] = [];
    const gaps: unknown[] = [];
    const recovery: string[] = [];
    client.onReplay((phase) => recovery.push(phase));
    client.subscribe('provider:item_event', (data) => items.push(data));
    client.subscribe(transportGapChannel, (data) => {
      gaps.push(data);
      expect(recovery.at(-1)).toBe('start');
    });
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    first.pushFrame({ type: 'hello', protocolVersion: PROTOCOL_VERSION, launchId, replayBaseline: { 'provider:turn_completed': 8 } });
    first.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 4, data: 'old launch' });
    first.pushFrame({ type: 'replay' });

    launchId = nextLaunch;
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(125);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    const replay = second.sent.find((frame) => frame.type === 'replay')!;
    expect(replay.lastSeqByChannel).toMatchObject({
      'provider:item_event': 4,
      'provider:turn_completed': 8,
    });
    second.pushFrame({ type: 'hello', protocolVersion: PROTOCOL_VERSION, launchId, replayBaseline: { 'provider:item_event': 10, 'provider:turn_completed': 12 } });
    // The restarted process already has more events than the old cursor.
    // Numeric overlap cannot produce a server gap: launch identity must
    // demand snapshot recovery, even for a quiet completion channel.
    expect(gaps).toEqual([]);
    second.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 2, data: 'new launch' });
    second.pushFrame({ type: 'replay' });
    expect(items).toEqual(restarted ? ['old launch', 'new launch'] : ['old launch']);
    expect(gaps).toEqual(restarted ? [
      { channel: 'provider:turn_completed', seq: 0 },
      { channel: 'provider:item_event', seq: 0 },
    ] : []);
    expect(recovery.at(-1)).toBe('complete');
    client.close();
  });

  it('keeps restart recovery pending when the first replay disconnects', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const items: unknown[] = [];
    const gaps: unknown[] = [];
    client.subscribe('provider:item_event', (item) => items.push(item));
    client.subscribe(transportGapChannel, (gap) => gaps.push(gap));
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    first.pushFrame({ type: 'hello', protocolVersion: PROTOCOL_VERSION, launchId: 'before-restart' });
    first.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 50, data: 'old process' });
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(125);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    second.pushFrame({ type: 'hello', protocolVersion: PROTOCOL_VERSION, launchId: 'after-restart' });
    second.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 1, data: 'partial replay' });
    second.triggerClose();
    await vi.advanceTimersByTimeAsync(250);
    const third = MockWebSocket.instances[2]!;
    third.acceptOpen();
    third.pushFrame({ type: 'hello', protocolVersion: PROTOCOL_VERSION, launchId: 'after-restart' });
    expect(gaps).toEqual([]);
    expect(items).toEqual(['old process']);
    third.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 1, data: 'complete replay' });
    third.pushFrame({ type: 'replay' });
    expect(items).toEqual(['old process', 'complete replay']);
    expect(gaps).toEqual([{ channel: 'provider:item_event', seq: 0 }]);
    client.close();
  });

  // A client that saw three channels on launch-a and has just received the
  // hello of a restarted launch-b on its second socket, before that
  // socket's replay completes.
  async function restartedReplay(): Promise<{ client: ReturnType<typeof createWSClient>; second: MockWebSocket; gaps: unknown[] }> {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    let launchId = 'launch-a';
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ ...(await bootstrap()), launchId }),
    });
    const gaps: unknown[] = [];
    client.subscribe(transportGapChannel, (gap) => gaps.push(gap));
    for (const channel of ['thread:updated', 'provider:item_event', 'provider:turn_completed']) {
      client.subscribe(channel, () => {});
    }
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    first.pushFrame({ type: 'hello', protocolVersion: PROTOCOL_VERSION, launchId });
    first.pushFrame({ type: 'event', channel: 'thread:updated', seq: 40, data: {} });
    first.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 50, data: {} });
    first.pushFrame({ type: 'event', channel: 'provider:turn_completed', seq: 60, data: {} });
    first.pushFrame({ type: 'replay' });
    launchId = 'launch-b';
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(125);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    second.pushFrame({ type: 'hello', protocolVersion: PROTOCOL_VERSION, launchId });
    return { client, second, gaps };
  }

  it('emits one gap per channel when a restart replay also carries explicit markers', async () => {
    const { client, second, gaps } = await restartedReplay();
    // An above-head marker answers a cursor past the new head; a
    // ring-absent one a cursor the ring no longer covers. turn_completed
    // gets no marker: the new process overtook its old cursor.
    second.pushFrame({ type: 'event', channel: 'thread:updated', seq: 2, gap: true });
    second.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 0, gap: true });
    second.pushFrame({ type: 'replay' });
    expect(gaps).toEqual([
      { channel: 'thread:updated', seq: 2 },
      { channel: 'provider:item_event', seq: 0 },
      { channel: 'provider:turn_completed', seq: 0 },
    ]);
    client.close();
  });

  it('keeps the restart gap for a channel whose marker named only some threads', async () => {
    const { client, second, gaps } = await restartedReplay();
    second.pushFrame({ type: 'event', channel: 'thread:updated', seq: 2, gap: true, gapThreads: ['t1'] });
    second.pushFrame({ type: 'replay' });
    expect(gaps).toEqual([
      { channel: 'thread:updated', seq: 2, threads: ['t1'] },
      { channel: 'thread:updated', seq: 0 },
      { channel: 'provider:item_event', seq: 0 },
      { channel: 'provider:turn_completed', seq: 0 },
    ]);
    client.close();
  });

  it('emits one gap per channel when a restart replay overflows the buffer', async () => {
    const { client, second, gaps } = await restartedReplay();
    const text = 'x'.repeat(MAX_REPLAY_BUFFER_CHARS / 2);
    for (const seq of [1, 2, 3]) second.pushFrame({ type: 'event', channel: 'provider:item_event', seq, data: text });
    second.pushFrame({ type: 'replay' });
    const channels = gaps.map((gap) => (gap as { channel: string }).channel);
    expect(channels.sort()).toEqual(['provider:item_event', 'provider:turn_completed', 'thread:updated']);
    client.close();
  });

  it('orders replay before overtaking live events while RPC replies keep flowing', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const items: unknown[] = [];
    client.subscribe('provider:item_event', (item) => items.push(item));
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    first.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 1, data: 'before outage' });
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(125);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    second.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 4, data: 'live' });
    const call = client.callByID(2, []);
    await flushMicrotasks();
    const id = second.sent.find((frame) => frame.type === 'rpc')!.id;
    second.pushFrame({ type: 'rpc', id, result: 'answered during replay' });
    await expect(call).resolves.toBe('answered during replay');
    second.pushFrame({ type: 'batch', events: [
      { channel: 'provider:item_event', seq: 2, data: 'missed prose' },
      { channel: 'provider:item_event', seq: 3, data: 'missed tool' },
      { channel: 'provider:item_event', seq: 4, data: 'live' },
    ] });
    expect(items).toEqual(['before outage']);
    second.pushFrame({ type: 'replay' });
    expect(items).toEqual(['before outage', 'missed prose', 'missed tool', 'live']);
    second.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 5, data: 'after replay' });
    expect(items.at(-1)).toBe('after replay');
    client.close();
  });

  it('marks a replay resumed only on a connection that replaced an earlier one', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const recovery: string[] = [];
    client.onReplay((phase, resumed) => recovery.push(`${phase}:${resumed}`));
    client.subscribe('provider:item_event', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    first.pushFrame({ type: 'replay' });
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(125);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    second.pushFrame({ type: 'replay' });
    expect(recovery).toEqual(['start:false', 'complete:false', 'start:true', 'complete:true']);
    client.close();
  });

  it('retires stalled replay despite live traffic and retries unchanged cursors without resending a mutation', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const items: unknown[] = [];
    const recovery: string[] = [];
    const diagnostics = vi.fn();
    client.setDiagnosticsSink(diagnostics);
    client.onReplay((phase) => recovery.push(phase));
    client.subscribe('provider:item_event', (item) => items.push(item));
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    first.pushFrame({ type: 'replay' });
    first.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 1, data: 'before' });
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(125);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    second.deferClose = true;
    // Neither overtaking events nor successful RPCs/heartbeats prove replay
    // finished. A native bridge can also lose the marker without losing pings.
    for (let elapsed = 0; elapsed < REPLAY_TIMEOUT_MS - STALE_CHECK_INTERVAL_MS; elapsed += STALE_CHECK_INTERVAL_MS) {
      second.pushFrame({ type: 'ping' });
      second.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 3, data: 'live' });
      await vi.advanceTimersByTimeAsync(STALE_CHECK_INTERVAL_MS);
    }
    const mutation = client.callByName('test.SendMessage', ['once']);
    const rejected = expect(mutation).rejects.toBeInstanceOf(DisconnectedError);
    await flushMicrotasks();
    expect(second.sent.filter((frame) => frame.type === 'rpc')).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(STALE_CHECK_INTERVAL_MS);
    await rejected;
    expect(second.readyState).toBe(2); // close callback has not arrived
    expect(client.getStatus().status).toBe('reconnecting');
    expect(client.getStatus().nextAttemptAt! - Date.now()).toBe(250); // incomplete replay earned no backoff reset
    expect(recovery).toEqual(['start', 'complete', 'start', 'cancel']);
    expect(items).toEqual(['before']);
    expect(diagnostics).toHaveBeenCalledWith('transport: replay did not complete; forcing reconnect');
    // No user action or close callback is required to restart recovery.
    await vi.advanceTimersByTimeAsync(250);
    const third = MockWebSocket.instances[2]!;
    third.acceptOpen();
    expect(third.sent.find((frame) => frame.type === 'replay')).toMatchObject({
      lastSeqByChannel: { 'provider:item_event': 1 },
    });
    expect(third.sent.some((frame) => frame.type === 'rpc')).toBe(false);
    second.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 999, data: 'retired' });
    second.pushFrame({ type: 'replay' });
    second.flushClose();
    third.pushFrame({ type: 'batch', events: [
      { channel: 'provider:item_event', seq: 2, data: 'missed' },
      { channel: 'provider:item_event', seq: 3, data: 'live' },
    ] });
    third.pushFrame({ type: 'replay' });
    expect(items).toEqual(['before', 'missed', 'live']);
    expect(recovery).toEqual(['start', 'complete', 'start', 'cancel', 'start', 'complete']);
    // Completing recovery disarms its replay deadline while ordinary heartbeats
    // keep the socket alive. There is no stale timer from the retired socket.
    for (let elapsed = 0; elapsed < REPLAY_TIMEOUT_MS * 2; elapsed += 15_000) {
      await vi.advanceTimersByTimeAsync(15_000);
      third.pushFrame({ type: 'ping' });
    }
    expect(third.readyState).toBe(1);
    expect(MockWebSocket.instances).toHaveLength(3);
    client.close();
  });

  it.each(['document', 'native'] as const)('gives paused %s replay a full completion window after resume', async (lifecycle) => {
    vi.useFakeTimers();
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const socket = MockWebSocket.instances[0]!;
    socket.acceptOpen();
    socket.pushFrame({ type: 'ping' });
    let visibilityState: DocumentVisibilityState = 'visible';
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => visibilityState });
    try {
      await vi.advanceTimersByTimeAsync(REPLAY_TIMEOUT_MS - STALE_CHECK_INTERVAL_MS);
      if (lifecycle === 'native') client.setLease('background');
      else {
        visibilityState = 'hidden';
        document.dispatchEvent(new Event('visibilitychange'));
      }
      await vi.advanceTimersByTimeAsync(REPLAY_TIMEOUT_MS * 3);
      expect(socket.readyState).toBe(1);
      if (lifecycle === 'native') client.setLease('active');
      else {
        visibilityState = 'visible';
        document.dispatchEvent(new Event('visibilitychange'));
      }
      await vi.advanceTimersByTimeAsync(REPLAY_TIMEOUT_MS - STALE_CHECK_INTERVAL_MS);
      expect(socket.readyState).toBe(1);
      // A slow but complete replay can use almost the whole transfer budget.
      socket.pushFrame({ type: 'replay' });
      await vi.advanceTimersByTimeAsync(STALE_CHECK_INTERVAL_MS);
      expect(socket.readyState).toBe(1);
    } finally {
      delete (document as { visibilityState?: unknown }).visibilityState;
      client.close();
    }
  });

  it('does not charge ordinary first-connection traffic to notification replay', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const activated = vi.fn();
    client.subscribe('notification:activated', activated);
    await flushMicrotasks();
    const socket = MockWebSocket.instances[0]!;
    socket.acceptOpen();
    socket.pushFrame({ type: 'event', channel: 'notification:activated', seq: 1, data: { threadId: 'target' } });
    const text = 'x'.repeat(MAX_REPLAY_BUFFER_CHARS / 2);
    for (const seq of [1, 2, 3]) socket.pushFrame({ type: 'event', channel: 'provider:item_event', seq, data: text });
    socket.pushFrame({ type: 'replay' });
    // `replayed` is true even on the first connection for this channel: it is
    // the one channel seeded at cursor zero, so what drains here is the
    // retained ring — a toast clicked before this page had a socket.
    expect(activated).toHaveBeenCalledExactlyOnceWith({ threadId: 'target' }, 1, true);
    client.close();
  });

  it('recovers snapshots when reconnect payloads exceed the buffer budget', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const items: unknown[] = [];
    const gaps: unknown[] = [];
    client.subscribe('provider:item_event', (item) => items.push(item));
    client.subscribe('provider:turn_completed', () => {});
    client.subscribe(transportGapChannel, (gap) => gaps.push(gap));
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(125);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    const text = 'x'.repeat(MAX_REPLAY_BUFFER_CHARS / 2);
    for (const seq of [1, 2, 3]) second.pushFrame({ type: 'event', channel: 'provider:item_event', seq, data: text });
    second.pushFrame({ type: 'replay' });
    expect(items).toEqual([]);
    expect(gaps).toContainEqual({ channel: 'provider:item_event', seq: 3 });
    expect(gaps).toContainEqual({ channel: 'provider:turn_completed', seq: 0 });
    second.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 4, data: 'live after recovery' });
    expect(items).toEqual(['live after recovery']);
    client.close();
  });

  it('emits transport:gap and console.warn on a gap event', async () => {
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const gaps: unknown[] = [];
    const channel: unknown[] = [];
    client.subscribe(transportGapChannel, (data) => {
      gaps.push(data);
    });
    client.subscribe('provider:item_event', (data) => {
      channel.push(data);
    });
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.pushFrame({
      type: 'event',
      channel: 'provider:item_event',
      seq: 42,
      data: { kind: 'tool_call' },
      gap: true,
    });

    expect(warn).toHaveBeenCalled();
    expect(gaps).toEqual([{ channel: 'provider:item_event', seq: 42 }]);
    // The originating event still dispatches to its channel — gap is a
    // signal that the client's history is incomplete, not an instruction
    // to drop the event itself.
    expect(channel).toEqual([{ kind: 'tool_call' }]);

    client.close();
  });

  // The server names the threads whose frames it dropped; anything but a
  // well-formed list is reported and read as an unattributed gap, whose
  // recovery covers every thread.
  it('carries a gap marker\'s thread attribution and drops a malformed one', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    vi.spyOn(console, 'debug').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const gaps: unknown[] = [];
    client.subscribe(transportGapChannel, (data) => { gaps.push(data); });
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 1, data: null, gap: true, gapThreads: ['t-a', 't-b'] });
    ws.pushFrame({ type: 'batch', events: [{ channel: 'provider:item_event', seq: 2, data: {}, gap: true, gapThreads: ['t-c'] }] });
    const malformed: unknown[] = ['t-a', [], [''], [7], Array.from({ length: 257 }, (_, i) => `t-${i}`), ['x'.repeat(257)]];
    malformed.forEach((gapThreads, index) => {
      ws.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 3 + index, data: null, gap: true, gapThreads });
    });

    expect(gaps).toEqual([
      { channel: 'provider:item_event', seq: 1, threads: ['t-a', 't-b'] },
      { channel: 'provider:item_event', seq: 2, threads: ['t-c'] },
      ...malformed.map((_, index) => ({ channel: 'provider:item_event', seq: 3 + index })),
    ]);
    for (const gap of gaps.slice(2)) expect(gap).not.toHaveProperty('threads');
    expect(client.getUnknownInputStats().kinds['gap-threads']).toBe(malformed.length);
    client.close();
  });

  // The server emits a gap marker whose seq sits BELOW our cursor when
  // our cursor sits above its head — the backend restarted and re-seeded
  // every channel from 1. Dedup must not eat it, or the cursor stays
  // stranded above the new head and every live event on that channel is
  // discarded forever.
  it('honours a gap marker whose seq is below the tracked cursor', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const gaps: unknown[] = [];
    const channel: unknown[] = [];
    client.subscribe(transportGapChannel, (data) => gaps.push(data));
    client.subscribe('thread:updated', (data) => channel.push(data));
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    // Climb to seq 900 against the old backend.
    ws.pushFrame({ type: 'event', channel: 'thread:updated', seq: 900, data: 'old' });
    expect(channel).toEqual(['old']);

    // New backend: the replay answers our above-head cursor with a gap
    // marker at ITS head (seq 2), then live events resume from there.
    ws.pushFrame({ type: 'event', channel: 'thread:updated', seq: 2, data: null, gap: true });
    expect(gaps).toEqual([{ channel: 'thread:updated', seq: 2 }]);
    expect(warn).toHaveBeenCalled();

    ws.pushFrame({ type: 'event', channel: 'thread:updated', seq: 3, data: 'fresh' });
    expect(channel).toEqual(['old', 'fresh']);

    // The cursor was adopted downward, so the reconnect handshake asks
    // the new backend for events after ITS seq, not the stale 900.
    ws.triggerClose();
    await vi.advanceTimersByTimeAsync(150);
    expect(MockWebSocket.instances).toHaveLength(2);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await flushMicrotasks();
    expect(second.sent[0]).toMatchObject({
      type: 'replay',
      lastSeqByChannel: { 'thread:updated': 3 },
    });

    client.close();
  });

  // The RING-ABSENT marker, which is the other half of the same restart
  // story (internal/transport/eventbus.go Replay). Rings are created at
  // the first Emit, so a channel the restarted backend has not emitted
  // on yet answers a stale cursor with a marker at seq 0 rather than
  // with silence. Seq 0 is below every seq the bus can mint, so this
  // asserts the cursor resets far enough for the very first live frame
  // (seq 1) to pass the dedup check.
  it('accepts a gap marker at seq 0 and lets the next live seq 1 through', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const gaps: unknown[] = [];
    const channel: unknown[] = [];
    client.subscribe(transportGapChannel, (data) => gaps.push(data));
    client.subscribe('provider:item_event', (data) => channel.push(data));
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    // Climb against the backend that is about to restart.
    ws.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 4200, data: 'old' });
    expect(channel).toEqual(['old']);

    // The restarted backend has no ring for this channel, so its replay
    // answers the reset marker.
    ws.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 0, data: null, gap: true });
    expect(gaps).toEqual([{ channel: 'provider:item_event', seq: 0 }]);

    // Without the reset this frame is dropped as a duplicate of 4200,
    // and so is every frame after it until the new sequence overtakes.
    ws.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 1, data: 'fresh' });
    expect(channel).toEqual(['old', 'fresh']);

    // No spurious drop report: seq 1 is exactly one past the reset
    // cursor, so the forward-skip heuristic must stay quiet.
    expect(gaps).toEqual([{ channel: 'provider:item_event', seq: 0 }]);

    client.close();
  });

  it('rejects a gap event missing seq as malformed event-shape', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const gaps: unknown[] = [];
    const received: unknown[] = [];
    client.subscribe(transportGapChannel, data => gaps.push(data));
    client.subscribe('provider:item_event', data => received.push(data));
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await flushMicrotasks();
    first.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 4200, data: 'old' });
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(125);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await flushMicrotasks();

    // Every event frame (including gap:true) must carry a valid non-negative seq;
    // missing seq is rejected as malformed event-shape (leaving cursor 4200 intact).
    second.pushFrame({ type: 'event', channel: 'provider:item_event', seq: 1, data: 'fresh' });
    second.pushFrame({ type: 'batch', events: [
      { channel: 'provider:item_event', gap: true, data: null },
      { channel: 'provider:item_event', data: 'malformed ordinary event' },
    ] });
    expect(received).toEqual(['old']);
    second.pushFrame({ type: 'replay' });
    expect(gaps).toEqual([]);
    expect(received).toEqual(['old']);
    expect(client.getUnknownInputStats().kinds).toEqual({ 'event-shape': 2 });
    client.close();
  });

  it('routes standalone vs piggybacked gap frames according to seq and payload nullability', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const gaps: unknown[] = [];
    const ready: unknown[] = [];
    const errors: unknown[] = [];
    const keybindings: unknown[] = [];
    const threads: unknown[] = [];
    client.subscribe(transportGapChannel, (data) => gaps.push(data));
    client.subscribe('updater:ready', (data) => ready.push(data));
    client.subscribe('updater:error', (data) => errors.push(data));
    client.subscribe('keybindings:updated', (data) => keybindings.push(data));
    client.subscribe('thread:updated', (data) => threads.push(data));
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    // Omitted-data standalone markers suppress channel dispatch; explicit
    // `data: null` with seq > 0 on nullable channels IS a real piggybacked emission.
    ws.pushFrame({ type: 'event', channel: 'updater:error', seq: 5, gap: true });
    ws.pushFrame({ type: 'event', channel: 'keybindings:updated', seq: 5, gap: true });
    ws.pushFrame({ type: 'event', channel: 'updater:ready', seq: 1, gap: true });
    // seq: 0 with data: null is a ring-absent marker, not a real emission.
    ws.pushFrame({ type: 'event', channel: 'updater:ready', seq: 0, data: null, gap: true });
    expect(errors).toEqual([]);
    expect(keybindings).toEqual([]);
    expect(ready).toEqual([]);

    // Piggybacked gap with real payload dispatches both; ordinary non-gap null Signal dispatches.
    ws.pushFrame({ type: 'event', channel: 'updater:error', seq: 6, data: { stage: 'download', message: 'boom' }, gap: true });
    ws.pushFrame({ type: 'event', channel: 'keybindings:updated', seq: 6, data: null });
    expect(errors).toEqual([{ stage: 'download', message: 'boom' }]);
    expect(keybindings).toEqual([null]);

    ws.pushFrame({ type: 'event', channel: 'keybindings:updated', seq: 7, data: null, gap: true });
    ws.pushFrame({ type: 'event', channel: 'updater:ready', seq: 2, data: null, gap: true });
    expect(keybindings).toEqual([null, null]);
    expect(ready).toEqual([null]);

    // Non-nullable channel with data: null still suppresses data dispatch.
    ws.pushFrame({ type: 'event', channel: 'thread:updated', seq: 3, data: null, gap: true });
    expect(threads).toEqual([]);
    expect(gaps).toEqual([
      { channel: 'updater:error', seq: 5 },
      { channel: 'keybindings:updated', seq: 5 },
      { channel: 'updater:ready', seq: 1 },
      { channel: 'updater:ready', seq: 0 },
      { channel: 'updater:error', seq: 6 },
      { channel: 'keybindings:updated', seq: 7 },
      { channel: 'updater:ready', seq: 2 },
      { channel: 'thread:updated', seq: 3 },
    ]);

    client.close();
  });

  // A gap-flagged event that is genuinely stale still resyncs: gap is an
  // instruction, and the marker's seq is authoritative in both
  // directions. This is the same code path as above driven from the
  // opposite side, so a future "only reset downward" shortcut fails here.
  it('adopts the gap marker seq even when it moves the cursor forward', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('thread:updated', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.pushFrame({ type: 'event', channel: 'thread:updated', seq: 5, data: 'a' });
    ws.pushFrame({ type: 'event', channel: 'thread:updated', seq: 40, data: null, gap: true });
    ws.triggerClose();
    await vi.advanceTimersByTimeAsync(150);
    expect(MockWebSocket.instances).toHaveLength(2);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await flushMicrotasks();
    expect(second.sent[0]).toMatchObject({
      type: 'replay',
      lastSeqByChannel: { 'thread:updated': 40 },
    });

    client.close();
  });

  // Mid-connection drop detection. The bus drops non-blockingly into a
  // full subscriber buffer and records nothing, so the forward seq skip
  // on the next event is the ONLY evidence — and for an edge-triggered
  // channel (one frame per state change) the only thing standing between
  // a dropped frame and permanently stale UI.
  it('fires transport:gap on a forward seq skip and still dispatches the event', async () => {
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const gaps: unknown[] = [];
    const seen: unknown[] = [];
    client.subscribe(transportGapChannel, (data) => gaps.push(data));
    client.subscribe('git:status', (data) => seen.push(data));
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.pushFrame({ type: 'event', channel: 'git:status', seq: 4, data: { cwd: '/a' } });
    expect(gaps).toEqual([]);

    // seq 5 and 6 were dropped into a full subscriber buffer.
    ws.pushFrame({ type: 'event', channel: 'git:status', seq: 7, data: { cwd: '/b' } });

    expect(gaps).toEqual([{ channel: 'git:status', seq: 7 }]);
    expect(warn).toHaveBeenCalledWith(expect.stringContaining('dropped 2 event(s) on git:status'));
    // The carried event is real data, not a marker — it must be delivered.
    expect(seen).toEqual([{ cwd: '/a' }, { cwd: '/b' }]);

    // The cursor advanced to the event we did receive, so the next
    // contiguous one is not a second gap.
    ws.pushFrame({ type: 'event', channel: 'git:status', seq: 8, data: { cwd: '/c' } });
    expect(gaps).toHaveLength(1);
    expect(seen).toHaveLength(3);

    client.close();
  });

  it('does not fire transport:gap on contiguous seqs or a channel first event', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const gaps: unknown[] = [];
    client.subscribe(transportGapChannel, (data) => gaps.push(data));
    client.subscribe('mcp:status', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    // First event of a channel has no cursor to skip past, whatever its
    // seq — the client joined mid-stream, it didn't miss anything.
    ws.pushFrame({ type: 'event', channel: 'mcp:status', seq: 91, data: { name: 'a' } });
    ws.pushFrame({ type: 'event', channel: 'mcp:status', seq: 92, data: { name: 'b' } });
    ws.pushFrame({ type: 'event', channel: 'mcp:status', seq: 93, data: { name: 'c' } });
    // A duplicate is dedup-dropped, and must not read as a backward gap.
    ws.pushFrame({ type: 'event', channel: 'mcp:status', seq: 93, data: { name: 'c' } });
    // Interleaving another channel doesn't confuse the per-channel cursor.
    ws.pushFrame({ type: 'event', channel: 'pr:updated', seq: 1, data: {} });
    ws.pushFrame({ type: 'event', channel: 'mcp:status', seq: 94, data: { name: 'd' } });

    expect(gaps).toEqual([]);

    client.close();
  });

  it('detects a forward seq skip inside a batch frame', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const gaps: unknown[] = [];
    const seen: unknown[] = [];
    client.subscribe(transportGapChannel, (data) => gaps.push(data));
    client.subscribe('pr:updated', (data) => seen.push(data));
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.pushFrame({
      type: 'batch',
      events: [
        { channel: 'pr:updated', seq: 10, data: { v: 1 } },
        { channel: 'other:channel', seq: 1, data: {} },
        { channel: 'pr:updated', seq: 14, data: { v: 2 } },
      ],
    });

    expect(gaps).toEqual([{ channel: 'pr:updated', seq: 14 }]);
    expect(seen).toEqual([{ v: 1 }, { v: 2 }]);

    client.close();
  });

  it('does not double-fire the synthetic gap for an explicit gap:true frame', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const gaps: unknown[] = [];
    client.subscribe(transportGapChannel, (data) => gaps.push(data));
    client.subscribe('thread:updated', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.pushFrame({ type: 'event', channel: 'thread:updated', seq: 3, data: 'a' });
    // A server gap marker skips far forward. The explicit path already
    // dispatched for it; the skip check must not fire a second time.
    ws.pushFrame({ type: 'event', channel: 'thread:updated', seq: 30, data: null, gap: true });

    expect(gaps).toEqual([{ channel: 'thread:updated', seq: 30 }]);

    // The marker adopted the cursor, so the next live event is contiguous
    // and the detection is armed again from there.
    ws.pushFrame({ type: 'event', channel: 'thread:updated', seq: 31, data: 'b' });
    expect(gaps).toHaveLength(1);

    client.close();
  });

  // Across a reconnect a forward skip is not evidence of a drop: Replay
  // answers an ephemeral channel with nothing and a latest-only channel
  // with just its newest frame, both by design. Judging those against the
  // carried-over cursor would resync spuriously on every reconnect.
  it('does not treat a post-reconnect seq jump as a mid-connection drop', async () => {
    vi.useFakeTimers();
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const gaps: unknown[] = [];
    client.subscribe(transportGapChannel, (data) => gaps.push(data));
    client.subscribe('system:stats', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    first.pushFrame({ type: 'event', channel: 'system:stats', seq: 5, data: { cpu: 1 } });
    expect(gaps).toEqual([]);

    first.triggerClose();
    await vi.advanceTimersByTimeAsync(125);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await flushMicrotasks();

    // Samples 6..80 were emitted while we were away; the capacity-1 ring
    // replays only the newest, with no gap marker.
    second.pushFrame({ type: 'event', channel: 'system:stats', seq: 81, data: { cpu: 2 } });
    expect(gaps).toEqual([]);

    // Detection re-arms from the first event observed on THIS connection.
    second.pushFrame({ type: 'replay' });
    second.pushFrame({ type: 'event', channel: 'system:stats', seq: 90, data: { cpu: 3 } });
    expect(gaps).toEqual([{ channel: 'system:stats', seq: 90 }]);

    client.close();
  });

  it('backs off exponentially between reconnect attempts', async () => {
    vi.useFakeTimers();
    // random=0 makes the jittered delay 0; we want to verify the
    // `base` doubles between attempts. Capture the timer delays via a
    // setTimeout spy.
    vi.spyOn(Math, 'random').mockReturnValue(0.999);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    client.subscribe('foo', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    // First reconnect: base = 250 * 2^0 = 250, jitter ~= 250 * 0.999.
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(125);
    expect(MockWebSocket.instances).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(150);
    expect(MockWebSocket.instances).toHaveLength(2);

    const second = MockWebSocket.instances[1]!;
    // Drop the second connect before it opens so the next attempt
    // increments the backoff exponent.
    second.triggerClose();

    // Second reconnect: base = 250 * 2^1 = 500. We confirm 250ms is
    // not enough, but 500ms is.
    await vi.advanceTimersByTimeAsync(250);
    expect(MockWebSocket.instances).toHaveLength(2);
    await vi.advanceTimersByTimeAsync(300);
    expect(MockWebSocket.instances).toHaveLength(3);

    client.close();
  });

  it.each(['ticket JSON', 'socket constructor'] as const)(
    'recovers a failed %s with only its standing subscription', async (failure) => {
      localStorage.clear();
      vi.spyOn(console, 'warn').mockImplementation(() => {});
      let client: ReturnType<typeof createWSClient> | undefined;
      try {
        if (failure === 'ticket JSON') {
          await redeemPairing(
            { v: 1, backendId: 'b', endpoint: 'http://example', token: 'link-token' },
            'Test browser',
            (async () => new Response(JSON.stringify({
              sessionId: 'sess-1', credential: 'cred-1', expiresAtMs: Date.now() + 900_000,
            }))) as typeof fetch,
          );
        }
        vi.useFakeTimers();
        vi.spyOn(Math, 'random').mockReturnValue(0.5);
        const failureCause = new SyntaxError('incomplete dial ticket');
        const ticketFetch = vi.fn()
          .mockResolvedValueOnce({ ok: true, headers: new Headers(), json: async () => { throw failureCause; } })
          .mockImplementation(async () => new Response(JSON.stringify({ ticket: 'recovered-ticket' })));
        vi.stubGlobal('fetch', ticketFetch);
        let constructions = 0;
        class RecoveringSocket extends MockWebSocket {
          constructor(url: string) {
            constructions++;
            if (failure === 'socket constructor' && constructions === 1) throw failureCause;
            super(url);
          }
        }
        client = createWSClient({ WebSocketCtor: RecoveringSocket as unknown as typeof WebSocket, bootstrap });
        const seen: unknown[] = [];
        client.subscribe('thread:updated', (data) => seen.push(data));
        const firstAttempt = client.ready();
        const rejected = expect(firstAttempt).rejects.toMatchObject({ name: 'DisconnectedError', cause: failureCause });
        await vi.advanceTimersByTimeAsync(0);
        await rejected;
        expect(client.getStatus()).toMatchObject({ status: 'reconnecting' });
        expect(MockWebSocket.instances).toHaveLength(0);

        // No new call, subscription, focus event, or manual retry drives recovery.
        await vi.advanceTimersByTimeAsync(150);
        expect(MockWebSocket.instances).toHaveLength(1);
        const socket = MockWebSocket.instances[0]!;
        socket.acceptOpen();
        socket.pushFrame({ type: 'event', channel: 'thread:updated', seq: 1, data: { id: 'new-thread' } });
        await flushMicrotasks();
        expect(seen).toEqual([{ id: 'new-thread' }]);
        expect(client.getStatus()).toMatchObject({ status: 'connected' });
        await expect(client.ready()).resolves.toBeUndefined();
        if (failure === 'ticket JSON') {
          expect(ticketFetch).toHaveBeenCalledTimes(2);
          expect(new URL(socket.url).searchParams.get('ticket')).toBe('recovered-ticket');
        }
      } finally {
        client?.close();
        clearPairedSession();
        vi.unstubAllGlobals();
      }
    },
  );

  it('wraps a malformed-bootstrap failure as a transport error and keeps the cause', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    // Stub global fetch with a response that returns invalid JSON.
    const fetchMock = vi.fn(async () => ({
      ok: true,
      status: 200,
      headers: new Headers({ 'content-type': 'application/json' }),
      json: async () => {
        throw new SyntaxError('Unexpected token');
      },
    }));
    vi.stubGlobal('fetch', fetchMock);

    const client = createWSClient({ WebSocketCtor: FakeCtor });
    const p = client.callByID(1, []);
    let caught: unknown;
    try {
      await p;
    } catch (err) {
      caught = err;
    }
    // The caller must see a TRANSPORT-class failure, not the raw
    // SyntaxError: a manifest that would not parse means the request was
    // never sent, and a caller with side effects classifies on
    // DisconnectedError to decide whether "nothing happened" is safe to
    // assume. The original error survives as `cause` so triage keeps it.
    expect(caught).toBeInstanceOf(DisconnectedError);
    expect((caught as DisconnectedError).cause).toBeInstanceOf(SyntaxError);
    expect((caught as DisconnectedError).diagnostic).toContain('Unexpected token');
    client.close();
    vi.unstubAllGlobals();
  });

  it.each([
    ['rejects bootstrap missing wsUrl', { launchId: 'launch-1' }, /missing wsUrl/],
    ['rejects bootstrap with non-ws scheme', { wsUrl: 'http://untrusted.invalid/', token: 'x' }, /scheme not ws\/wss/],
  ] as const)('%s', async (_name, manifest, message) => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const fetchMock = vi.fn(async () => ({
      ok: true,
      status: 200,
      headers: new Headers({ 'content-type': 'application/json' }),
      json: async () => manifest,
    }));
    vi.stubGlobal('fetch', fetchMock);

    const client = createWSClient({ WebSocketCtor: FakeCtor });
    const p = client.callByID(1, []);
    let caught: unknown;
    try {
      await p;
    } catch (err) {
      caught = err;
    }
    expect((caught as DisconnectedError).diagnostic).toMatch(message);
    client.close();
    vi.unstubAllGlobals();
  });

  it('opens the manifest wsUrl with only the identity parameters appended', async () => {
    // The page's credential is the HttpOnly cookie the manifest fetch
    // set, and the browser attaches it to a same-origin upgrade by
    // itself. Nothing that could function as a credential may be
    // appended here — that would be one the page could read, the exact
    // thing this transport no longer has.
    //
    // The two identity parameters are the deliberate exception, and are
    // asserted as an exhaustive allow-list rather than by presence: they
    // are self-asserted, unauthenticated, and grant nothing. The server
    // uses them to say WHICH SCREEN wrote a row, never whether it may.
    // Adding a third parameter here has to be a decision, not a drift.
    const wsUrl = `ws://${window.location.host}/ws`;
    const fetchMock = vi.fn(async () => ({
      ok: true,
      status: 200,
      headers: new Headers({ 'content-type': 'application/json' }),
      json: async () => ({ wsUrl, launchId: 'launch-1', remote: true }),
    }));
    vi.stubGlobal('fetch', fetchMock);

    try {
      const client = createWSClient({ WebSocketCtor: FakeCtor });
      const p = client.callByID(1, []);
      await vi.waitFor(() => expect(MockWebSocket.instances).toHaveLength(1));
      const ws = MockWebSocket.instances[0]!;
      const opened = new URL(ws.url);
      expect(`${opened.protocol}//${opened.host}${opened.pathname}`).toBe(wsUrl);
      expect([...opened.searchParams.keys()].sort()).toEqual(['conn', 'did']);
      expect(opened.searchParams.get('did')).toBe(getDeviceId());
      expect(opened.searchParams.get('conn')).toBe(getConnectionId());
      // A page served over the network holds no grant of its own. The
      // suite's posture is a local page holding every scope, so these
      // fail unless the fetched manifest's locality was published.
      expect(grantedScopes().source).toBe('unpaired');
      expect(hasScope('host')).toBe(false);
      expect(hasScope('threads:operate', '')).toBe(false);

      ws.acceptOpen();
      await flushMicrotasks();
      const id = ws.sent[1]!.id as string;
      ws.pushFrame({ type: 'rpc', id, result: 'ok' });
      await expect(p).resolves.toBe('ok');
      client.close();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('spends the URL ticket once and boots a reload without one', async () => {
    // First load carries ?t=; the manifest fetch spends it and scrubs
    // the URL. A reload (second client, scrubbed URL) fetches with no
    // ticket at all — the cookie the exchange set is the credential from
    // then on, so nothing script-readable has to survive the scrub.
    window.history.replaceState(null, '', '/?t=ticket-1');
    const fetchMock = vi.fn(async () => ({
      ok: true,
      status: 200,
      headers: new Headers({ 'content-type': 'application/json' }),
      json: async () => ({ wsUrl: `ws://${window.location.host}/ws`, launchId: 'launch-1' }),
    }));
    vi.stubGlobal('fetch', fetchMock);

    try {
      const first = createWSClient({ WebSocketCtor: FakeCtor });
      void first.callByID(1, []).catch(() => {});
      await vi.waitFor(() => expect(window.location.search).toBe(''));
      expect(fetchMock).toHaveBeenCalledWith('/bootstrap.json?t=ticket-1', expect.anything());
      expect(window.location.search).toBe('');
      first.close();

      const second = createWSClient({ WebSocketCtor: FakeCtor });
      void second.callByID(1, []).catch(() => {});
      await flushMicrotasks();
      expect(fetchMock).toHaveBeenLastCalledWith('/bootstrap.json', expect.anything());
      second.close();
    } finally {
      window.history.replaceState(null, '', '/');
      vi.unstubAllGlobals();
    }
  });

  it('surfaces a refusal from a ticketless refetch', async () => {
    // Mid-session there is no ticket to present: the request carries the
    // cookie alone, and a server that no longer recognises it answers
    // the same unfingerprintable 404 it gives an unknown path.
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const fetchMock = vi.fn(async () => ({ ok: false, status: 404 }));
    vi.stubGlobal('fetch', fetchMock);

    try {
      const client = createWSClient({ WebSocketCtor: FakeCtor });
      let caught: unknown;
      try {
        await client.callByID(1, []);
      } catch (err) {
        caught = err;
      }
      expect((caught as DisconnectedError).diagnostic).toMatch(/HTTP 404/);
      expect(fetchMock).toHaveBeenCalledWith('/bootstrap.json', expect.anything());
      client.close();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('omits methodId when caller passes 0 (sentinel for ByName fallback)', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    // ByID(0, …) — methodId 0 is reserved as the "fall through to method
    // name" sentinel in Wails-generated bindings.
    const p = client.callByID(0, ['x']);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    const frame = ws.sent[1]! as { methodId?: number; type: string; id: string };
    expect(frame.type).toBe('rpc');
    expect(frame).not.toHaveProperty('methodId');

    ws.pushFrame({ type: 'rpc', id: frame.id, result: 'ok' });
    await expect(p).resolves.toBe('ok');
    client.close();
  });

  it('keeps a passive read quiet when its deadline beats the silent replay watchdog', async () => {
    vi.useFakeTimers();
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const answer = client.callByID(1, []).catch((error: unknown) => error);
    // The call starts before hello. Hold the replay completion frame and
    // every heartbeat so its watchdog expires just after the RPC.
    await vi.advanceTimersByTimeAsync(1);
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await vi.advanceTimersByTimeAsync(RPC_TIMEOUT_MS - 1);
    const error = await answer;
    expect(error).toMatchObject({ code: 'timeout' });
    expect(isPassiveConnectionFailure(error)).toBe(true);
    expect(isPassiveConnectionFailure(new TransportError('timeout', 'refused'))).toBe(false);
    client.close();
  });

  it('waits out the budget a method declares, and the default for the rest', async () => {
    const [budgeted, budgetMs] = Object.entries(METHOD_BUDGETS_MS).map(([id, ms]) => [Number(id), ms] as const)[0]!;
    expect(budgetMs).toBeGreaterThan(DEFAULT_METHOD_BUDGET_MS);
    expect(rpcWaitMs(budgeted)).toBe(budgetMs + METHOD_ANSWER_MARGIN_MS);
    expect(rpcWaitMs(1)).toBe(RPC_TIMEOUT_MS);
    expect(rpcWaitMs(undefined)).toBe(RPC_TIMEOUT_MS);
    expect(RPC_TIMEOUT_MS).toBe(DEFAULT_METHOD_BUDGET_MS + METHOD_ANSWER_MARGIN_MS);

    vi.useFakeTimers();
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const long = client.callByID(budgeted, []).catch((err) => err);
    const ordinary = client.callByID(1, []).catch((err) => err);
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    ws.pushFrame({ type: 'replay' });
    await vi.advanceTimersByTimeAsync(0);

    const advanceWithPings = async (ms: number) => {
      let left = ms;
      while (left > 0) {
        const step = Math.min(left, 15_000);
        await vi.advanceTimersByTimeAsync(step);
        left -= step;
        if (ws.readyState === 1) ws.pushFrame({ type: 'ping' });
      }
    };

    let longSettled = false;
    void long.then(() => { longSettled = true; });
    await advanceWithPings(RPC_TIMEOUT_MS + 1);
    const ordinaryCaught = await ordinary;
    expect(ordinaryCaught).toBeInstanceOf(TransportError);
    expect((ordinaryCaught as TransportError).code).toBe('timeout');
    expect(isPassiveConnectionFailure(ordinaryCaught)).toBe(false);
    expect(longSettled).toBe(false);

    await advanceWithPings(rpcWaitMs(budgeted) - RPC_TIMEOUT_MS - 2);
    expect(longSettled).toBe(false);
    await vi.advanceTimersByTimeAsync(2);
    const caught = (await long) as TransportError;
    expect(caught.code).toBe('timeout');
    expect(caught.message).toContain(`${rpcWaitMs(budgeted)}ms`);
    client.close();
  });

  it('close() during pending reconnect cancels the timer', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('foo', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    first.triggerClose();
    expect(MockWebSocket.instances).toHaveLength(1);

    // Close before the backoff fires.
    client.close();

    // Advance well past the backoff window — no new socket should appear.
    await vi.advanceTimersByTimeAsync(5_000);
    expect(MockWebSocket.instances).toHaveLength(1);
  });

  it('isolates a throwing subscriber so siblings on the channel still receive', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const diagnostics: Array<{ message: string; detail?: string }> = [];
    client.setDiagnosticsSink((message, detail) => diagnostics.push({ message, detail }));
    const a = vi.fn(() => {
      throw new Error('boom');
    });
    const b = vi.fn();
    client.subscribe('x', a);
    client.subscribe('x', b);

    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.pushFrame({ type: 'event', channel: 'x', seq: 1, data: 'hi' });
    expect(a).toHaveBeenCalled();
    expect(b).toHaveBeenCalled();
    // Console output is invisible in production builds; the throw must
    // reach the persisted error log.
    const threw = diagnostics.filter((d) => d.message === 'transport: event subscriber threw');
    expect(threw).toHaveLength(1);
    expect(threw[0]!.detail).toMatch(/^x\nError: boom/);
    client.close();
  });

  it('respects unsubscribe of a sibling handler that occurs during dispatch', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const b = vi.fn();
    let offB: (() => void) | null = null;
    const a = vi.fn(() => {
      offB?.();
    });
    client.subscribe('x', a);
    offB = client.subscribe('x', b);

    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.pushFrame({ type: 'event', channel: 'x', seq: 1, data: 'hi' });
    expect(a).toHaveBeenCalledTimes(1);
    // a unsubscribed b synchronously, so b should not see this event.
    expect(b).not.toHaveBeenCalled();
    client.close();
  });

  it.each([
    'bad_params',
    'method_error',
    'internal',
    'shutting_down',
    'method_not_found',
  ])('preserves FrameError code %s on the caller', async (code) => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const p = client.callByID(1, []);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    const id = ws.sent[1]!.id as string;
    ws.pushFrame({ type: 'rpc', id, error: { code, message: `${code}-msg` } });
    let caught: unknown;
    try {
      await p;
    } catch (err) {
      caught = err;
    }
    expect(caught).toBeInstanceOf(TransportError);
    expect((caught as TransportError).code).toBe(code);
    client.close();
  });

  it('updates lastSeqByChannel even when no subscribers are registered', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    // Trigger an initial connect via an RPC the test never resolves.
    client.callByID(1, []).catch(() => {});
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    // No subscribers on this channel.
    ws.pushFrame({ type: 'event', channel: 'unsubscribed', seq: 9, data: { v: 1 } });
    ws.triggerClose();
    await vi.advanceTimersByTimeAsync(125);

    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    expect(second.sent[0]).toEqual({
      type: 'replay',
      lastSeqByChannel: { 'notification:activated': 0, unsubscribed: 9 },
    });
    client.close();
  });

  it('fails the matching pending RPC with DisconnectedError when send throws', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const p = client.callByID(1, []);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    // Pre-arm the failure so the next .send (the RPC frame) throws.
    // The replay frame fires first on open; arm AFTER it goes out.
    ws.acceptOpen();
    await flushMicrotasks();
    // At this point the replay frame has flushed; arm send to fail and
    // fire a follow-up RPC.
    ws.sendError = new Error('send broken');
    const p2 = client.callByID(2, []);
    await flushMicrotasks();
    let caught: unknown;
    try {
      await p2;
    } catch (err) {
      caught = err;
    }
    expect(caught).toBeInstanceOf(DisconnectedError);
    expect((caught as DisconnectedError).diagnostic).toMatch(/send failed/);

    // Sanity: the original RPC is still pending until the socket actually
    // closes — failing one frame's send doesn't drain the whole map.
    ws.triggerClose();
    let caughtFirst: unknown;
    try {
      await p;
    } catch (err) {
      caughtFirst = err;
    }
    expect(caughtFirst).toBeInstanceOf(DisconnectedError);
    client.close();
  });

  it('evicts the oldest channel from lastSeqByChannel when capacity exceeds MAX_REPLAY_CHANNELS', async () => {
    // The bookkeeping cap mirrors the server-side limit; without
    // eviction, a remote emitting distinct channel names could grow the
    // client's Map past the wire-frame cap. This
    // test pins the eviction order: the oldest entry (insertion order)
    // is the one that drops.
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('any-channel', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    // Drive past the cap. recordChannelSeq is private but reachable
    // via the message handler — push event frames with synthetic
    // channel names. The eviction policy is "oldest first" via Map
    // insertion order.
    for (let i = 0; i < MAX_REPLAY_CHANNELS + 5; i++) {
      ws.pushFrame({
        type: 'event',
        channel: `ch-${i}`,
        seq: i + 1,
        data: { i },
      });
    }
    await flushMicrotasks();

    // Disconnect to force a reconnect and capture the next replay frame.
    // The replay frame's lastSeqByChannel is exactly the post-eviction
    // bookkeeping; the oldest 5 entries (ch-0..ch-4) should be missing.
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    ws.triggerClose();
    await vi.advanceTimersByTimeAsync(125);

    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await flushMicrotasks();
    const replay = second.sent[0]! as { lastSeqByChannel: Record<string, number> };
    expect(replay.lastSeqByChannel).toBeDefined();
    const trackedChannels = Object.keys(replay.lastSeqByChannel);
    expect(trackedChannels.length).toBeLessThanOrEqual(MAX_REPLAY_CHANNELS);
    // The newest channel must still be tracked; the oldest must NOT be.
    const newestKey = `ch-${MAX_REPLAY_CHANNELS + 4}`;
    expect(replay.lastSeqByChannel[newestKey]).toBe(MAX_REPLAY_CHANNELS + 5);
    // The first batch should have been evicted.
    expect(replay.lastSeqByChannel['ch-0']).toBeUndefined();

    client.close();
  });

  it('rejects new RPCs with client_overloaded when pending exceeds MAX_PENDING_RPCS', async () => {
    // Defensive cap so a buggy caller can't unbounded-grow the pending
    // map. The first MAX_PENDING_RPCS calls succeed (sit pending); the
    // overflow call rejects synchronously with a TransportError carrying
    // the documented code.
    vi.useFakeTimers();
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    // Queue enough RPCs to fill the cap. We don't have to await any —
    // they remain pending until close. Filling MAX_PENDING_RPCS in a
    // single test is heavy (10k entries) but still fast in v8 because
    // the path is fully synchronous up to the WS write.
    const queued: Promise<unknown>[] = [];
    for (let i = 0; i < MAX_PENDING_RPCS; i++) {
      queued.push(client.callByID(1, []).catch(() => {}));
    }
    // The next call exceeds the cap. dispatchRPC rejects synchronously
    // before scheduling any timer, so we don't need to advance timers.
    let caught: unknown;
    try {
      await client.callByID(1, []);
    } catch (err) {
      caught = err;
    }
    expect(caught).toBeInstanceOf(TransportError);
    expect((caught as TransportError).code).toBe('client_overloaded');

    // Drain queued promises by closing the client; otherwise they
    // would surface as unhandled rejections after this test exits.
    client.close();
    await Promise.allSettled(queued);
  });

  it('onStatusChange reports connected after open and reconnecting after close', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const events: string[] = [];
    const off = client.onStatusChange((snap) => {
      events.push(snap.status);
    });

    // First snapshot: seeded synchronously as 'disconnected'.
    expect(events).toEqual(['disconnected']);

    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    expect(events).toContain('connected');

    first.triggerClose();
    // The close handler synchronously sets 'reconnecting'.
    expect(events.at(-1)).toBe('reconnecting');

    off();
    client.close();
  });

  it('an RPC dispatched during a queued backoff fires the attempt immediately', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    // Escalate the ladder so the queued delay (500ms) clearly exceeds
    // the collapse floor: close → attempt (125ms) → close → attempt
    // (250ms) → close, leaving a 500ms backoff queued.
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(130);
    MockWebSocket.instances[1]!.triggerClose();
    await vi.advanceTimersByTimeAsync(260);
    MockWebSocket.instances[2]!.triggerClose();
    expect(MockWebSocket.instances).toHaveLength(3);

    // Sit out the rate floor (the last attempt just started), then
    // dispatch an RPC — the demand collapse must start the attempt
    // right away instead of waiting out the remaining ~240ms.
    await vi.advanceTimersByTimeAsync(RECONNECT_INITIAL_MS + 10);
    expect(MockWebSocket.instances).toHaveLength(3);
    const p = client.callByID(9, ['now']);
    await vi.advanceTimersByTimeAsync(0);
    expect(MockWebSocket.instances).toHaveLength(4);

    // The RPC rides the accelerated attempt: same scheduled
    // connectPromise settles on open and the frame goes out.
    const fourth = MockWebSocket.instances[3]!;
    fourth.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    const rpcFrame = fourth.sent.find((f) => f.type === 'rpc')!;
    expect(rpcFrame).toMatchObject({ methodId: 9, params: ['now'] });
    fourth.pushFrame({ type: 'rpc', id: rpcFrame.id, result: 'ok' });
    await expect(p).resolves.toBe('ok');

    // The original backoff timer was cancelled — advancing past it must
    // not mint a fifth socket.
    await vi.advanceTimersByTimeAsync(1_000);
    expect(MockWebSocket.instances).toHaveLength(4);

    client.close();
  });

  describe('a settled outage', () => {
    // Fails every attempt the ladder makes until the outage is `ms` old:
    // each socket closes before it opens, the way a computer that is asleep
    // answers.
    async function failEveryAttemptFor(ms: number): Promise<void> {
      const end = Date.now() + ms;
      while (Date.now() < end) {
        const last = MockWebSocket.instances.at(-1)!;
        if (last.readyState === 0) last.triggerClose();
        await vi.advanceTimersByTimeAsync(250);
      }
    }

    async function settledOutage(): Promise<ReturnType<typeof createWSClient>> {
      vi.useFakeTimers();
      vi.spyOn(Math, 'random').mockReturnValue(0.5);
      installComputerNamer((key) => (key === 'nexus' ? { name: 'Nexus', local: false } : null));
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap, backend: 'nexus' });
      client.subscribe('x', () => {});
      await vi.advanceTimersByTimeAsync(0);
      MockWebSocket.instances[0]!.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      MockWebSocket.instances[0]!.triggerClose();
      await failEveryAttemptFor(UNREACHABLE_SETTLE_MS + 1_000);
      return client;
    }

    it('refuses a call at once, naming the computer, and still fires the queued attempt', async () => {
      const client = await settledOutage();
      // Out of the demand floor, so this call may collapse the backoff.
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
      const last = MockWebSocket.instances.at(-1)!;
      if (last.readyState === 0) last.triggerClose();
      await vi.advanceTimersByTimeAsync(RECONNECT_INITIAL_MS + 10);
      const dialed = MockWebSocket.instances.length;

      const refused = client.callByID(9, ['now']);
      const outcome = await Promise.race([
        refused.then(() => 'resolved', (err: unknown) => err),
        flushMicrotasks().then(() => 'pending'),
      ]);
      expect(outcome).toBeInstanceOf(DisconnectedError);
      expect(outcome).toMatchObject({ reason: 'offline', backend: 'nexus', terminal: false, message: 'Nexus is offline.' });
      expect(errString(outcome)).toBe('Nexus is offline.');
      expect(userFacingError(outcome)).toBe('Nexus is offline.');

      // The call was still demand: the queued attempt runs now, and a
      // computer that answers it is used by the next call.
      await vi.advanceTimersByTimeAsync(0);
      expect(MockWebSocket.instances).toHaveLength(dialed + 1);
      const back = MockWebSocket.instances.at(-1)!;
      back.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      const next = client.callByID(9, ['again']);
      await vi.advanceTimersByTimeAsync(0);
      const frame = back.sent.find((f) => f.type === 'rpc' && (f.params as unknown[] | undefined)?.[0] === 'again')!;
      back.pushFrame({ type: 'rpc', id: frame.id, result: 'ok' });
      await expect(next).resolves.toBe('ok');
      client.close();
    });

    it('waits on the attempt a wake starts instead of refusing beside it', async () => {
      const client = await settledOutage();
      client.triggerReconnect();
      const call = client.callByID(9, ['after-retry']);
      await vi.advanceTimersByTimeAsync(0);
      const retried = MockWebSocket.instances.at(-1)!;
      expect(retried.readyState).toBe(0);
      retried.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      const frame = retried.sent.find((f) => f.type === 'rpc')!;
      retried.pushFrame({ type: 'rpc', id: frame.id, result: 'ok' });
      await expect(call).resolves.toBe('ok');
      client.close();
    });

    it('waits on an attempt already in flight once a person asks for one', async () => {
      const client = await settledOutage();
      // Let the queued attempt start, so Retry finds it in flight.
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
      const inFlight = MockWebSocket.instances.at(-1)!;
      expect(inFlight.readyState).toBe(0);
      await expect(client.callByID(9, [])).rejects.toMatchObject({ reason: 'offline' });
      client.triggerReconnect();
      const call = client.callByID(9, ['after-retry']);
      await vi.advanceTimersByTimeAsync(0);
      inFlight.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      const frame = inFlight.sent.find((f) => f.type === 'rpc')!;
      inFlight.pushFrame({ type: 'rpc', id: frame.id, result: 'ok' });
      await expect(call).resolves.toBe('ok');
      client.close();
    });

    it('waits on the attempt the host starts when it reports the computer reachable', async () => {
      const client = await settledOutage();
      client.notifyBackendReachable();
      const call = client.callByID(9, ['reachable']);
      await vi.advanceTimersByTimeAsync(0);
      const probe = MockWebSocket.instances.at(-1)!;
      expect(probe.readyState).toBe(0);
      probe.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      const frame = probe.sent.find((f) => f.type === 'rpc')!;
      probe.pushFrame({ type: 'rpc', id: frame.id, result: 'ok' });
      await expect(call).resolves.toBe('ok');
      client.close();
    });

    it('waits on the overdue attempt that wakes the ladder after the machine slept', async () => {
      const client = await settledOutage();
      const delay = client.getStatus().nextAttemptAt! - Date.now();
      expect(delay).toBeLessThan(SLEEP_WATCH_INTERVAL_MS);
      // The machine slept past the threshold; the queued attempt is the first
      // timer to run on wake, before the sleep watch or a visibility event.
      vi.setSystemTime(Date.now() + SLEEP_GAP_THRESHOLD_MS + 10_000);
      await vi.advanceTimersByTimeAsync(delay);
      const woke = MockWebSocket.instances.at(-1)!;
      expect(woke.readyState).toBe(0);
      const call = client.callByID(9, ['after-sleep']);
      await vi.advanceTimersByTimeAsync(0);
      woke.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      const frame = woke.sent.find((f) => f.type === 'rpc')!;
      woke.pushFrame({ type: 'rpc', id: frame.id, result: 'ok' });
      await expect(call).resolves.toBe('ok');
      client.close();
    });

    it('waits on the wake its own call finds when it is the first thing to run after the machine slept', async () => {
      const client = await settledOutage();
      vi.setSystemTime(Date.now() + SLEEP_GAP_THRESHOLD_MS + 10_000);
      // No timer has run since the machine woke: the call is first.
      const call = client.callByID(9, ['first-after-sleep']);
      await vi.advanceTimersByTimeAsync(0);
      const woke = MockWebSocket.instances.at(-1)!;
      expect(woke.readyState).toBe(0);
      woke.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      const frame = woke.sent.find((f) => f.type === 'rpc')!;
      woke.pushFrame({ type: 'rpc', id: frame.id, result: 'ok' });
      await expect(call).resolves.toBe('ok');
      client.close();
    });

    it('refuses again once the wake attempt fails too', async () => {
      const client = await settledOutage();
      client.triggerReconnect();
      await vi.advanceTimersByTimeAsync(0);
      MockWebSocket.instances.at(-1)!.triggerClose();
      await vi.advanceTimersByTimeAsync(0);
      await expect(client.callByID(9, [])).rejects.toMatchObject({ reason: 'offline', message: 'Nexus is offline.' });
      client.close();
    });

    it('lets a younger outage wait for its next attempt', async () => {
      vi.useFakeTimers();
      vi.spyOn(Math, 'random').mockReturnValue(0.5);
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap, backend: 'nexus' });
      client.subscribe('x', () => {});
      await vi.advanceTimersByTimeAsync(0);
      MockWebSocket.instances[0]!.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      MockWebSocket.instances[0]!.triggerClose();
      await failEveryAttemptFor(UNREACHABLE_SETTLE_MS - 5_000);
      const call = client.callByID(9, ['restart']);
      let settled = false;
      void call.then(() => { settled = true; }, () => { settled = true; });
      await vi.advanceTimersByTimeAsync(0);
      expect(settled).toBe(false);
      // The backend came back: the call goes through on the next attempt.
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
      const back = MockWebSocket.instances.at(-1)!;
      back.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      const frame = back.sent.find((f) => f.type === 'rpc')!;
      back.pushFrame({ type: 'rpc', id: frame.id, result: 'ok' });
      await expect(call).resolves.toBe('ok');
      client.close();
    });
  });

  it('rate-floors the RPC demand collapse so background RPCs cannot defeat backoff', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    first.triggerClose();
    // The failed attempt just started; an RPC arriving inside the
    // RECONNECT_INITIAL_MS floor (e.g. the diagnostics flush reacting
    // to the disconnect) must NOT fire the queued attempt early.
    const p = client.callByID(9, ['later']).catch(() => {});
    await vi.advanceTimersByTimeAsync(0);
    expect(MockWebSocket.instances).toHaveLength(1);

    // The queued backoff still runs on its own schedule and the RPC
    // rides that attempt.
    await vi.advanceTimersByTimeAsync(130);
    expect(MockWebSocket.instances).toHaveLength(2);
    client.close();
    await p;
  });

  it('paces passive demand by the rung, so a poll loop cannot pace the ladder', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    // Climb: close -> attempt (125ms) -> close -> attempt (250ms) ->
    // close, leaving a rung of base 1000ms queued at 500ms.
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(130);
    MockWebSocket.instances[1]!.triggerClose();
    await vi.advanceTimersByTimeAsync(260);
    MockWebSocket.instances[2]!.triggerClose();
    expect(MockWebSocket.instances).toHaveLength(3);

    // The first demand of the outage probes at once, as it always has.
    await vi.advanceTimersByTimeAsync(RECONNECT_INITIAL_MS + 10);
    const opener = client.callByID(9, ['poll']).catch(() => {});
    await vi.advanceTimersByTimeAsync(0);
    expect(MockWebSocket.instances).toHaveLength(4);

    // It fails too, queuing a rung of base 2000ms at 1000ms.
    MockWebSocket.instances[3]!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);

    // A background loader now polls every 50ms straight through that
    // rung. Not one of those polls dials: demand already spent this
    // rung's budget on the call above, so the ladder keeps the pace.
    const polls: Promise<unknown>[] = [];
    for (let i = 0; i < 12; i += 1) {
      polls.push(client.callByID(10 + i, ['poll']).catch(() => {}));
      await vi.advanceTimersByTimeAsync(50);
    }
    expect(MockWebSocket.instances).toHaveLength(4);

    // And the ladder's own attempt still runs at its scheduled 1000ms.
    await vi.advanceTimersByTimeAsync(500);
    expect(MockWebSocket.instances).toHaveLength(5);

    client.close();
    await Promise.all([opener, ...polls]);
  });

  it('page resume fires the queued attempt immediately and resets the ladder', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    // Escalate the ladder with two failed visible-session attempts:
    // close -> attempt (125ms) -> close -> attempt (250ms) -> close.
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(130);
    MockWebSocket.instances[1]!.triggerClose();
    await vi.advanceTimersByTimeAsync(260);
    MockWebSocket.instances[2]!.triggerClose();
    expect(MockWebSocket.instances).toHaveLength(3);

    // Third backoff is now queued at base 250*2^2=1000 -> 500ms with
    // random=0.5. A true resume signal must not wait for it.
    document.dispatchEvent(new Event('resume'));
    await vi.advanceTimersByTimeAsync(0);
    expect(MockWebSocket.instances).toHaveLength(4);

    // The reset also applies to the NEXT failure: dropping the resumed
    // attempt schedules at the initial delay again (125ms), not the
    // escalated one.
    MockWebSocket.instances[3]!.triggerClose();
    await vi.advanceTimersByTimeAsync(130);
    expect(MockWebSocket.instances).toHaveLength(5);

    client.close();
  });

  it('ordinary visibilitychange without a sleep gap uses rate-limited passive demand without resetting ladder height', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    // Escalate to attempt 2 (base 1000ms -> 500ms delay).
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(130);
    MockWebSocket.instances[1]!.triggerClose();
    await vi.advanceTimersByTimeAsync(260);
    MockWebSocket.instances[2]!.triggerClose();
    expect(MockWebSocket.instances).toHaveLength(3);

    // Wait past RECONNECT_INITIAL_MS (250ms) so the first visibilitychange
    // collapses the queued wait, without resetting reconnectAttempt.
    await vi.advanceTimersByTimeAsync(260);
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(0);
    expect(MockWebSocket.instances).toHaveLength(4);

    // Dropping that attempt keeps climbing (attempt 3: base 2000ms -> 1000ms),
    // and a rapid second visibilitychange is rate-limited by the rung.
    MockWebSocket.instances[3]!.triggerClose();
    await vi.advanceTimersByTimeAsync(300);
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(0);
    expect(MockWebSocket.instances).toHaveLength(4);

    client.close();
  });

  it('BFCache pageshow (persisted) wakes a queued reconnect immediately while non-persisted pageshow does not', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    // Queue a backoff wait.
    first.triggerClose();
    expect(MockWebSocket.instances).toHaveLength(1);

    // Initial-load pageshow (persisted=false) must not collapse backoff.
    const nonPersisted = Object.assign(new Event('pageshow'), { persisted: false });
    window.dispatchEvent(nonPersisted);
    await vi.advanceTimersByTimeAsync(0);
    expect(MockWebSocket.instances).toHaveLength(1);

    // BFCache restore (persisted=true) wakes immediately.
    const persisted = Object.assign(new Event('pageshow'), { persisted: true });
    window.dispatchEvent(persisted);
    await vi.advanceTimersByTimeAsync(0);
    expect(MockWebSocket.instances).toHaveLength(2);

    client.close();
  });

  it('a resume signal while the page is still hidden does not fire the queued attempt', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.999);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => 'hidden',
    });
    try {
      first.triggerClose();
      // A visibilitychange that lands while STILL hidden (minimise, tab
      // switch away) is not a resume — the queued backoff must keep its
      // schedule instead of firing early.
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.advanceTimersByTimeAsync(0);
      expect(MockWebSocket.instances).toHaveLength(1);
      // The ladder keeps escalating normally while hidden; the queued
      // attempt fires on its own schedule (249ms with random=0.999).
      await vi.advanceTimersByTimeAsync(250);
      expect(MockWebSocket.instances).toHaveLength(2);
    } finally {
      delete (document as { visibilityState?: unknown }).visibilityState;
    }

    client.close();
  });

  it('triggerReconnect settles the scheduled connectPromise for queued awaiters', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    first.triggerClose();
    // Queue a real awaiter behind the backoff: the RPC lands inside the
    // collapse rate floor, so it parks on the scheduled connectPromise.
    const p = client.callByID(11, ['queued']);
    await vi.advanceTimersByTimeAsync(0);
    expect(MockWebSocket.instances).toHaveLength(1);

    client.triggerReconnect();
    await vi.advanceTimersByTimeAsync(0);
    expect(MockWebSocket.instances).toHaveLength(2);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    // The retried attempt is the scheduled one — its replay frame went
    // out on the new socket, and the queued RPC rode it instead of
    // hanging on an abandoned promise.
    expect(second.sent[0]).toMatchObject({ type: 'replay' });
    const rpcFrame = second.sent.find((f) => f.type === 'rpc')!;
    expect(rpcFrame).toMatchObject({ methodId: 11, params: ['queued'] });
    second.pushFrame({ type: 'rpc', id: rpcFrame.id, result: 'rode-retry' });
    await expect(p).resolves.toBe('rode-retry');

    // The cancelled backoff timer must not produce a third socket later.
    await vi.advanceTimersByTimeAsync(1_000);
    expect(MockWebSocket.instances).toHaveLength(2);

    client.close();
  });

  it('triggerReconnect no-ops while a connect attempt is already in flight', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    first.triggerClose();
    // Let the backoff fire so an attempt is mid-flight (socket #2 is
    // CONNECTING, no backoff queued).
    await vi.advanceTimersByTimeAsync(130);
    expect(MockWebSocket.instances).toHaveLength(2);

    // Retry clicked while the attempt runs: racing a second connect
    // would mint a parallel socket and orphan this one.
    client.triggerReconnect();
    await vi.advanceTimersByTimeAsync(0);
    expect(MockWebSocket.instances).toHaveLength(2);

    MockWebSocket.instances[1]!.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().status).toBe('connected');

    client.close();
  });

  it('force-closes a stale socket once the server has proven it heartbeats', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const diagnostics: string[] = [];
    client.setDiagnosticsSink((m) => diagnostics.push(m));
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    first.pushFrame({ type: 'replay' });
    await vi.advanceTimersByTimeAsync(0);

    // One heartbeat arms the watchdog; then the socket goes silent
    // (half-open: no close event will ever fire on its own).
    first.pushFrame({ type: 'ping' });
    await vi.advanceTimersByTimeAsync(STALE_TRAFFIC_THRESHOLD_MS + 10_000);
    // Drain the post-close backoff so the reconnect attempt fires.
    await vi.advanceTimersByTimeAsync(1_000);

    // The watchdog force-closed the socket and the reconnect path took
    // over: a second socket exists after the (collapsed-cap) backoff.
    expect(first.readyState).toBe(3);
    expect(MockWebSocket.instances.length).toBeGreaterThanOrEqual(2);
    expect(diagnostics.some((m) => m.includes('no traffic'))).toBe(true);

    client.close();
  });

  it('defers stale-socket verdicts while hidden and starts a fresh window on resume', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    first.pushFrame({ type: 'replay' });
    await vi.advanceTimersByTimeAsync(0);
    first.pushFrame({ type: 'ping' });

    let visibilityState: DocumentVisibilityState = 'hidden';
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => visibilityState,
    });
    try {
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.advanceTimersByTimeAsync(STALE_TRAFFIC_THRESHOLD_MS * 3);
      expect(first.readyState).toBe(1);
      expect(MockWebSocket.instances).toHaveLength(1);

      visibilityState = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.advanceTimersByTimeAsync(STALE_TRAFFIC_THRESHOLD_MS);
      expect(first.readyState).toBe(1);

      await vi.advanceTimersByTimeAsync(STALE_CHECK_INTERVAL_MS);
      expect(first.readyState).toBe(3);
    } finally {
      delete (document as { visibilityState?: unknown }).visibilityState;
      client.close();
    }
  });

  it('keeps a socket alive while heartbeats keep arriving', async () => {
    vi.useFakeTimers();
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    first.pushFrame({ type: 'replay' });
    await vi.advanceTimersByTimeAsync(0);

    for (let i = 0; i < 6; i++) {
      first.pushFrame({ type: 'ping' });
      await vi.advanceTimersByTimeAsync(20_000);
    }
    expect(first.readyState).toBe(1);
    expect(MockWebSocket.instances).toHaveLength(1);

    client.close();
  });

  it('arms from hello with no capabilities or prior ping, and re-arms across reconnect', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen(false);
    first.pushFrame({ type: 'hello', protocolVersion: PROTOCOL_VERSION, capabilities: [], serverTimeMs: Date.now() });
    first.pushFrame({ type: 'replay' });
    await vi.advanceTimersByTimeAsync(STALE_TRAFFIC_THRESHOLD_MS + STALE_CHECK_INTERVAL_MS);
    expect(first.readyState).toBe(3);

    // Reconnect opens socket #2; the watchdog re-arms on its hello too.
    await vi.advanceTimersByTimeAsync(1_000);
    const second = MockWebSocket.instances.at(-1)!;
    expect(second).not.toBe(first);
    second.acceptOpen(false);
    second.pushFrame({ type: 'hello', protocolVersion: PROTOCOL_VERSION, capabilities: [], serverTimeMs: Date.now() });
    second.pushFrame({ type: 'replay' });
    await vi.advanceTimersByTimeAsync(STALE_TRAFFIC_THRESHOLD_MS + STALE_CHECK_INTERVAL_MS);
    expect(second.readyState).toBe(3);
    client.close();
  });

  it('probes a resumed socket once and clears verification on its reply', async () => {
    vi.useFakeTimers();
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen(false);
    ws.pushFrame({ type: 'hello', protocolVersion: PROTOCOL_VERSION, capabilities: [], serverTimeMs: Date.now() });
    ws.pushFrame({ type: 'replay' });
    client.setLease('background');
    window.dispatchEvent(new Event('online'));
    document.dispatchEvent(new Event('resume'));
    expect(ws.sent.filter((frame) => frame.type === 'ping')).toHaveLength(0);
    client.setLease('active');
    window.dispatchEvent(new Event('online'));
    document.dispatchEvent(new Event('resume'));
    expect(ws.sent.filter((frame) => frame.type === 'ping')).toHaveLength(1);
    expect(client.getStatus().checkingConnection).toBe(true);
    ws.pushFrame({ type: 'ping' });
    expect(client.getStatus().checkingConnection).toBe(false);
    client.close();
  });

  it('publishes resume verification without a false connection edge and clears it on traffic', async () => {
    vi.useFakeTimers();
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    ws.pushFrame({ type: 'replay' });
    ws.pushFrame({ type: 'ping' });
    const snapshots: TransportStatusSnapshot[] = [];
    client.onStatusChange((state) => snapshots.push(state));
    client.setLease('background');
    await vi.advanceTimersByTimeAsync(60_000);
    client.setLease('active');
    expect(client.getStatus()).toMatchObject({ status: 'connected', checkingConnection: true });
    ws.pushFrame({ type: 'event', channel: 'x', seq: 1, data: {} });
    expect(client.getStatus().checkingConnection).toBe(false);
    expect(ws.sent.filter((frame) => frame.type === 'ping')).toHaveLength(1);
    expect(snapshots.every((state) => state.status === 'connected')).toBe(true);
    expect(snapshots.map((state) => state.checkingConnection ?? false)).toEqual([false, true, false]);
    client.close();
  });

  it('does not let repeated resume signals postpone a silent socket deadline', async () => {
    vi.useFakeTimers();
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    ws.pushFrame({ type: 'replay' });
    ws.pushFrame({ type: 'ping' });
    client.setLease('background');
    client.setLease('active');
    for (let i = 0; i < 4; i++) {
      await vi.advanceTimersByTimeAsync(9_000);
      window.dispatchEvent(new Event('online'));
      document.dispatchEvent(new Event('resume'));
    }
    await vi.advanceTimersByTimeAsync(4_000);
    expect(ws.readyState).toBe(3);
    expect(client.getStatus().checkingConnection ?? false).toBe(false);
    client.close();
  });

  it('gives a second suspension a fresh verification window', async () => {
    vi.useFakeTimers();
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    ws.pushFrame({ type: 'replay' });
    ws.pushFrame({ type: 'ping' });
    client.setLease('background');
    client.setLease('active');
    await vi.advanceTimersByTimeAsync(20_000);
    client.setLease('background');
    await vi.advanceTimersByTimeAsync(60_000);
    client.setLease('active');
    await vi.advanceTimersByTimeAsync(20_000);
    expect(ws.readyState).toBe(1);
    expect(client.getStatus().checkingConnection).toBe(true);
    ws.pushFrame({ type: 'ping' });
    expect(client.getStatus().checkingConnection).toBe(false);
    client.close();
  });

  it('lets an explicit retry replace an unverified resumed socket immediately', async () => {
    vi.useFakeTimers();
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    ws.pushFrame({ type: 'replay' });
    ws.pushFrame({ type: 'ping' });
    client.setLease('background');
    client.setLease('active');
    client.triggerReconnect();
    await vi.advanceTimersByTimeAsync(0);
    expect(ws.readyState).toBe(3);
    expect(MockWebSocket.instances).toHaveLength(2);
    client.close();
  });

  it('sends active lease before the tagged wake ping and resolves probeDeliveryBoundary on the matching echo', async () => {
    vi.useFakeTimers();
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    ws.pushFrame({ type: 'replay' });
    ws.sent.length = 0;

    client.setLease('background');
    ws.sent.length = 0;
    client.setLease('active');

    expect(ws.sent[0]).toEqual({ type: 'lease', state: 'active' });
    expect(ws.sent[1]).toMatchObject({ type: 'ping', id: expect.any(String) });
    const pingId = (ws.sent[1] as { id: string }).id;

    // A second probeDeliveryBoundary call reuses the in-flight tagged ping.
    let resolved = false;
    const probe = client.probeDeliveryBoundary().then(() => { resolved = true; });
    expect(ws.sent.filter((frame) => frame.type === 'ping')).toHaveLength(1);

    // An inbound event before the matching echo does not close the boundary.
    ws.pushFrame({ type: 'event', channel: 'x', seq: 1, data: {} });
    await Promise.resolve();
    expect(resolved).toBe(false);

    // A mismatched ping id does not close the boundary either.
    ws.pushFrame({ type: 'ping', id: 'other' });
    await Promise.resolve();
    expect(resolved).toBe(false);

    // Matching echo closes the boundary immediately.
    ws.pushFrame({ type: 'ping', id: pingId });
    await probe;
    expect(resolved).toBe(true);
    client.close();
  });

  it('ignores bare keepalives for delivery boundaries and inbound progress, and retires probes on background', async () => {
    vi.useFakeTimers();
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    let progressCount = 0;
    const off = client.onInboundProgress(() => { progressCount += 1; });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    ws.pushFrame({ type: 'replay' });
    const baseline = progressCount;

    // Bare keepalive ping, system:stats telemetry, and watermarks do not count as inbound progress.
    ws.pushFrame({ type: 'ping' });
    ws.pushFrame({ type: 'event', channel: 'system:stats', seq: 1, data: {} });
    ws.pushFrame({ type: 'event', channel: 'x', seq: 1, data: null, watermark: true });
    expect(progressCount).toBe(baseline);
    ws.pushFrame({ type: 'event', channel: 'x', seq: 2, data: {} });
    expect(progressCount).toBe(baseline + 1);

    // A buffered bare server keepalive must NOT collapse the probe early;
    // backlog arriving >150ms later still precedes the matching tagged echo.
    ws.sent.length = 0;
    let firstResolved = false;
    const firstProbe = client.probeDeliveryBoundary(1_500).then(() => { firstResolved = true; });
    const firstId = (ws.sent.find((f) => f.type === 'ping') as { id: string }).id;
    ws.pushFrame({ type: 'ping' });
    await vi.advanceTimersByTimeAsync(500);
    expect(firstResolved).toBe(false);
    ws.pushFrame({ type: 'event', channel: 'x', seq: 3, data: {} });
    expect(firstResolved).toBe(false);
    ws.pushFrame({ type: 'ping', id: firstId });
    await firstProbe;
    expect(firstResolved).toBe(true);

    // Backgrounding retires an in-flight probe so the next wake sends a fresh
    // tagged ID and ignores a late echo from the earlier wake.
    ws.sent.length = 0;
    const retiredProbe = client.probeDeliveryBoundary(1_500);
    const staleId = (ws.sent.find((f) => f.type === 'ping') as { id: string }).id;
    client.setLease('background');
    await retiredProbe;
    ws.sent.length = 0;
    client.setLease('active');
    const freshId = (ws.sent.find((f) => f.type === 'ping') as { id: string }).id;
    expect(freshId).not.toBe(staleId);
    let secondResolved = false;
    const secondProbe = client.probeDeliveryBoundary(1_500).then(() => { secondResolved = true; });
    ws.pushFrame({ type: 'ping', id: staleId });
    await Promise.resolve();
    expect(secondResolved).toBe(false);
    ws.pushFrame({ type: 'ping', id: freshId });
    await secondProbe;
    expect(secondResolved).toBe(true);
    off();
    client.close();
  });

  it('does not force-close a remote socket while a RECENT RPC is in flight (mid-transfer guard)', async () => {
    vi.useFakeTimers();
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'ws://example/ws', token: 't', remote: true }),
    });
    const p = client.callByID(5, []);
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    first.pushFrame({ type: 'replay' });
    await vi.advanceTimersByTimeAsync(0);
    first.pushFrame({ type: 'ping' });

    // Silence INSIDE the threshold with the RPC still pending: a single
    // large response frame yields no message event until it is fully
    // received and blocks the heartbeats queued behind it, so the
    // watchdog stands down and lets the RPC timeout arbitrate.
    await vi.advanceTimersByTimeAsync(STALE_TRAFFIC_THRESHOLD_MS - STALE_CHECK_INTERVAL_MS);
    expect(first.readyState).toBe(1);

    // Once the response lands (no pending RPCs), renewed silence
    // force-closes as usual.
    const rpcFrame = first.sent.find((f) => f.type === 'rpc')!;
    first.pushFrame({ type: 'rpc', id: rpcFrame.id, result: 'ok' });
    await expect(p).resolves.toBe('ok');
    await vi.advanceTimersByTimeAsync(STALE_TRAFFIC_THRESHOLD_MS + STALE_CHECK_INTERVAL_MS);
    expect(first.readyState).toBe(3);

    client.close();
  });

  // A phone that slept through a network change wakes onto a socket the
  // browser still calls open. The screen re-issues its RPCs at once, and
  // every one of them is "recent" for as long as it keeps asking — so the
  // mid-transfer guard used to stand the verdict down indefinitely, and
  // each call ran out its own 60s timeout against a socket nothing would
  // ever close. A resume onto an open socket now demands one frame before
  // the guard applies again.
  it('convicts a half-open remote socket after a resume even under RPC load', async () => {
    vi.useFakeTimers();
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'ws://example/ws', token: 't', remote: true }),
    });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    first.pushFrame({ type: 'replay' });
    await vi.advanceTimersByTimeAsync(0);
    first.pushFrame({ type: 'ping' });

    client.setLease('background');
    await vi.advanceTimersByTimeAsync(STALE_TRAFFIC_THRESHOLD_MS * 4);
    expect(first.readyState).toBe(1);
    client.setLease('active');
    // The waking screen keeps a call in flight inside every silence window.
    const calls: Promise<unknown>[] = [];
    for (let i = 0; i < 4; i++) {
      calls.push(client.callByID(5, []).catch(() => {}));
      await vi.advanceTimersByTimeAsync(STALE_CHECK_INTERVAL_MS);
    }
    expect(first.readyState).toBe(3);

    // The same load on a socket that DID answer after the resume is the
    // ordinary mid-transfer case and stands the verdict down as before.
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_REMOTE_MS);
    const second = MockWebSocket.instances.at(-1)!;
    expect(second).not.toBe(first);
    second.acceptOpen();
    second.pushFrame({ type: 'replay' });
    await vi.advanceTimersByTimeAsync(0);
    second.pushFrame({ type: 'ping' });
    client.setLease('background');
    client.setLease('active');
    second.pushFrame({ type: 'ping' });
    for (let i = 0; i < 4; i++) {
      calls.push(client.callByID(5, []).catch(() => {}));
      await vi.advanceTimersByTimeAsync(STALE_CHECK_INTERVAL_MS);
    }
    expect(second.readyState).toBe(1);

    client.close();
    await Promise.all(calls);
  });

  // The other side of that guard, and the reason it is a WINDOW rather
  // than "is anything pending". A half-open remote socket keeps its
  // in-flight calls pending forever (no response is coming and no close
  // event is either), so a guard that stood down for any pending call
  // switched the watchdog off on exactly the connections it exists for,
  // and the app sat in `connected` until each RPC's own 60s timeout.
  it('force-closes a remote socket whose every pending RPC is older than the threshold', async () => {
    vi.useFakeTimers();
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'ws://example/ws', token: 't', remote: true }),
    });
    const p = client.callByID(5, []);
    p.catch(() => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    first.pushFrame({ type: 'replay' });
    await vi.advanceTimersByTimeAsync(0);
    first.pushFrame({ type: 'ping' });

    // The call stays pending and nothing arrives. Past the threshold it
    // can no longer be a transfer in progress: a response that had not
    // delivered a byte in that window IS the stall.
    await vi.advanceTimersByTimeAsync(STALE_TRAFFIC_THRESHOLD_MS + STALE_CHECK_INTERVAL_MS);
    expect(first.readyState).toBe(3);

    // And the reconnect path took over rather than the client sitting in
    // `connected` until the RPC's own 60s timeout.
    await vi.advanceTimersByTimeAsync(1_000);
    expect(MockWebSocket.instances.length).toBeGreaterThanOrEqual(2);

    client.close();
  });

  it('a retired socket closing late cannot clobber the live connection', async () => {
    vi.useFakeTimers();
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    first.pushFrame({ type: 'replay' });
    await vi.advanceTimersByTimeAsync(0);
    first.pushFrame({ type: 'ping' });

    // Simulate the real browser CLOSING window: close() moves the
    // socket out of OPEN but the close event arrives later.
    first.close = () => {
      first.readyState = 2; // CLOSING, no event yet
    };
    await vi.advanceTimersByTimeAsync(STALE_TRAFFIC_THRESHOLD_MS + STALE_CHECK_INTERVAL_MS);
    expect(first.readyState).toBe(2);

    // Fresh demand mints a successor while #1 is still CLOSING.
    const p = client.callByID(3, []);
    await vi.advanceTimersByTimeAsync(0);
    expect(MockWebSocket.instances).toHaveLength(2);
    const second = MockWebSocket.instances[1]!;
    second.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().status).toBe('connected');

    // Socket #1's close event finally lands. It must not null the live
    // socket, fail #2's pending RPCs, or schedule a reconnect.
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().status).toBe('connected');

    const rpcFrame = second.sent.find((f) => f.type === 'rpc')!;
    second.pushFrame({ type: 'rpc', id: rpcFrame.id, result: 'alive' });
    await expect(p).resolves.toBe('alive');

    // No reconnect was scheduled by the stale close.
    await vi.advanceTimersByTimeAsync(5_000);
    expect(MockWebSocket.instances).toHaveLength(2);

    client.close();
  });

  // Six failed visible attempts put an uncapped ladder far above the local
  // ceiling (250 * 2^6 = 16s). They also trip the bootstrap-cache
  // invalidation, and the remote backend must keep its ceiling across it.
  it.each([
    ['caps backoff at the local ceiling for a same-machine backend', false, RECONNECT_MAX_LOCAL_MS / 2, RECONNECT_MAX_LOCAL_MS],
    ['keeps the remote ceiling for a remote backend, across bootstrap invalidation', true, RECONNECT_MAX_LOCAL_MS, RECONNECT_MAX_REMOTE_MS],
  ] as const)('%s', async (_name, remote, delayAbove, delayAtMost) => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.999);

    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'ws://example/ws', token: 't', remote }),
    });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    MockWebSocket.instances[0]!.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    MockWebSocket.instances[0]!.triggerClose();

    for (let i = 0; i < 6; i++) {
      const before = MockWebSocket.instances.length;
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_REMOTE_MS);
      expect(MockWebSocket.instances.length).toBe(before + 1);
      MockWebSocket.instances.at(-1)!.triggerClose();
    }

    const snap = client.getStatus();
    expect(snap.status).toBe('reconnecting');
    expect(snap.nextAttemptAt).not.toBeNull();
    // The lower bound proves escalation actually happened before the cap.
    expect(snap.nextAttemptAt! - Date.now()).toBeGreaterThan(delayAbove);
    expect(snap.nextAttemptAt! - Date.now()).toBeLessThanOrEqual(delayAtMost);

    client.close();
  });

  it.each([
    ['an attached backend over loopback', 'remote-computer', true],
    ['a home backend over a non-loopback origin', undefined, false],
  ] as const)('uses the remote backoff ceiling from boot for %s', async (_name, backend, loopback) => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.999);
    vi.spyOn(console, 'warn').mockImplementation(() => {});

    const failingBootstrap = vi.fn<() => Promise<{ wsUrl: string }>>().mockRejectedValue(new Error('backend unreachable'));
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: failingBootstrap,
      ...(backend !== undefined ? { backend } : {}),
      loopbackOrigin: () => loopback,
    });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);

    // Six failed bootstrap attempts escalate past RECONNECT_MAX_LOCAL_MS (5s)
    // into RECONNECT_MAX_REMOTE_MS (30s), even though bootstrap never succeeded.
    for (let i = 0; i < 6; i++) {
      const before = failingBootstrap.mock.calls.length;
      const wait = Math.max(0, (client.getStatus().nextAttemptAt ?? Date.now()) - Date.now());
      await vi.advanceTimersByTimeAsync(wait);
      expect(failingBootstrap.mock.calls.length).toBe(before + 1);
    }

    const snap = client.getStatus();
    expect(snap.status).toBe('reconnecting');
    expect(snap.nextAttemptAt).not.toBeNull();
    expect(snap.nextAttemptAt! - Date.now()).toBeGreaterThan(RECONNECT_MAX_LOCAL_MS);
    expect(snap.nextAttemptAt! - Date.now()).toBeLessThanOrEqual(RECONNECT_MAX_REMOTE_MS);

    client.close();
  });

  it('passes probe: true on wake paths and clears the forced flag when bootstrap is cached', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.999);
    vi.spyOn(console, 'warn').mockImplementation(() => {});

    const bootstrapSpy = vi
      .fn<(opts?: { probe?: boolean }) => Promise<{ wsUrl: string }>>()
      .mockRejectedValue(new Error('backend unreachable'));
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: bootstrapSpy,
      backend: 'remote-computer',
      loopbackOrigin: () => true,
    });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    expect(bootstrapSpy).toHaveBeenLastCalledWith(undefined);

    // Explicit Retry, online, resume, persisted pageshow, and lease->active all force-probe.
    client.triggerReconnect();
    await vi.advanceTimersByTimeAsync(0);
    expect(bootstrapSpy).toHaveBeenLastCalledWith({ probe: true });

    // Next automatic backoff retry goes back to passive (no probe flag).
    const wait = Math.max(0, (client.getStatus().nextAttemptAt ?? Date.now()) - Date.now());
    await vi.advanceTimersByTimeAsync(wait);
    expect(bootstrapSpy).toHaveBeenLastCalledWith(undefined);

    window.dispatchEvent(new Event('online'));
    await vi.advanceTimersByTimeAsync(0);
    expect(bootstrapSpy).toHaveBeenLastCalledWith({ probe: true });

    document.dispatchEvent(new Event('resume'));
    await vi.advanceTimersByTimeAsync(0);
    expect(bootstrapSpy).toHaveBeenLastCalledWith({ probe: true });

    window.dispatchEvent(Object.assign(new Event('pageshow'), { persisted: true }));
    await vi.advanceTimersByTimeAsync(0);
    expect(bootstrapSpy).toHaveBeenLastCalledWith({ probe: true });

    client.setLease('background');
    client.setLease('active');
    await vi.advanceTimersByTimeAsync(0);
    expect(bootstrapSpy).toHaveBeenLastCalledWith({ probe: true });

    // notifyBackendReachable wakes without sending probe: true because Go already marked reachable.
    client.notifyBackendReachable();
    await vi.advanceTimersByTimeAsync(0);
    expect(bootstrapSpy).toHaveBeenLastCalledWith(undefined);

    client.close();

    // Explicit Retry on an attached backend drops the cached manifest and sends
    // probe: true immediately so it bypasses Go's offline cache on the first click,
    // while a subsequent passive refetch does not leak probe: true.
    const cachedSpy = vi
      .fn<(opts?: { probe?: boolean }) => Promise<{ wsUrl: string }>>()
      .mockResolvedValue({ wsUrl: 'ws://example/ws' });
    const cached = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: cachedSpy,
      backend: 'remote-computer',
      loopbackOrigin: () => true,
    });
    cached.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    MockWebSocket.instances.at(-1)!.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    expect(cachedSpy).toHaveBeenCalledTimes(1);

    MockWebSocket.instances.at(-1)!.triggerClose();
    cached.triggerReconnect();
    await vi.advanceTimersByTimeAsync(0);
    expect(cachedSpy).toHaveBeenCalledTimes(2);
    expect(cachedSpy).toHaveBeenLastCalledWith({ probe: true });
    MockWebSocket.instances.at(-1)!.triggerClose();

    // A non-Retry wake (online) while bootstrap is cached consumes nextBootstrapForced
    // so it does not leak onto a later passive refetch after 2 pre-open failures.
    window.dispatchEvent(new Event('online'));
    await vi.advanceTimersByTimeAsync(0);
    expect(cachedSpy).toHaveBeenCalledTimes(2);
    MockWebSocket.instances.at(-1)!.triggerClose();

    // 2nd pre-open failure drops the cached bootstrap; the next passive attempt
    // refetches WITHOUT a leaked probe: true.
    const w3 = Math.max(0, (cached.getStatus().nextAttemptAt ?? Date.now()) - Date.now());
    await vi.advanceTimersByTimeAsync(w3);
    expect(cachedSpy).toHaveBeenCalledTimes(3);
    expect(cachedSpy).toHaveBeenLastCalledWith(undefined);

    cached.close();
  });

  it('latches unauthorized on a first-boot 404 for an attached remote backend over loopback', async () => {
    vi.useFakeTimers();
    vi.spyOn(console, 'warn').mockImplementation(() => {});

    const refused = vi.fn<() => Promise<{ wsUrl: string }>>().mockRejectedValue(new BootstrapRejectedError(404));
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: refused,
      backend: 'remote-computer',
      loopbackOrigin: () => true,
    });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);

    expect(client.getStatus().status).toBe('unauthorized');
    expect(client.getStatus().nextAttemptAt).toBeNull();
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_REMOTE_MS * 2);
    expect(refused).toHaveBeenCalledTimes(1);

    client.close();
  });

  it('refetches bootstrap after two consecutive close-before-open failures', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const fetchSpy = vi
      .fn<() => Promise<{ wsUrl: string; token: string }>>()
      .mockResolvedValue({ wsUrl: 'ws://example/ws', token: 't' });
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap: fetchSpy });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    MockWebSocket.instances[0]!.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    expect(fetchSpy).toHaveBeenCalledTimes(1);

    // Simulate a restarted backend refusing the stale token: every new
    // socket dies before open. Attempts 1 and 2 reuse the cached
    // bootstrap; the failure threshold then drops the cache so attempt
    // 3 refetches.
    MockWebSocket.instances[0]!.triggerClose();
    for (let i = 0; i < 2; i++) {
      const before = MockWebSocket.instances.length;
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_REMOTE_MS);
      expect(MockWebSocket.instances.length).toBe(before + 1);
      MockWebSocket.instances.at(-1)!.triggerClose();
    }
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_REMOTE_MS);
    expect(fetchSpy).toHaveBeenCalledTimes(2);

    // The counter reset at invalidation: attempt 3's failure is failure
    // #1 of the next window, so attempt 4 still uses the cache…
    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_REMOTE_MS);
    expect(fetchSpy).toHaveBeenCalledTimes(2);
    // …and the second pair of failures invalidates again: attempt 5
    // refetches. Cadence is every 2 failures, not every failure.
    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_REMOTE_MS);
    expect(fetchSpy).toHaveBeenCalledTimes(3);

    client.close();
  });

  // A backend that accepts the handshake and then dies is the storm the
  // ladder exists for: resetting on `open` pinned every retry at the
  // jitter floor (~50ms), i.e. ~10 connects/second for as long as the
  // condition lasted.
  it('does not reset the backoff for a socket that dies right after opening', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.999);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);

    for (let i = 0; i < 5; i++) {
      const ws = MockWebSocket.instances.at(-1)!;
      ws.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      ws.triggerClose();
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
    }

    const stormed = MockWebSocket.instances.at(-1)!;
    stormed.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    // Just short of the stability window: still not a healthy backend.
    await vi.advanceTimersByTimeAsync(BACKOFF_RESET_AFTER_MS - 1_000);
    stormed.triggerClose();

    const snap = client.getStatus();
    expect(snap.status).toBe('reconnecting');
    expect(snap.nextAttemptAt).not.toBeNull();
    expect(snap.nextAttemptAt! - Date.now()).toBeGreaterThan(RECONNECT_MAX_LOCAL_MS / 2);

    client.close();
  });

  // A socket that OPENED and then died inside the stability window is the
  // VPN-rebuild flap (Tailscale settling under an established connection):
  // the upgrade proved route, credential and ticket, so the next attempts
  // go out at the floor — twice — before the ladder resumes climbing.
  it('retries at the floor after an opened socket dies young, twice, then climbs', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.999);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);

    const flap = async (): Promise<number> => {
      const ws = MockWebSocket.instances.at(-1)!;
      ws.acceptOpen();
      await vi.advanceTimersByTimeAsync(5_000);
      ws.triggerClose();
      const snap = client.getStatus();
      expect(snap.status).toBe('reconnecting');
      const delay = snap.nextAttemptAt! - Date.now();
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
      return delay;
    };

    expect(await flap()).toBeLessThanOrEqual(RECONNECT_INITIAL_MS);
    expect(await flap()).toBeLessThanOrEqual(RECONNECT_INITIAL_MS);
    // The allowance is spent: the third flap climbs like any failure.
    expect(await flap()).toBeGreaterThan(RECONNECT_INITIAL_MS);

    client.close();
  });

  it('resets the backoff after a connection that stayed up past the stability window', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.999);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);

    // Climb the ladder on sockets that never open.
    MockWebSocket.instances[0]!.triggerClose();
    for (let i = 0; i < 4; i++) {
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
      MockWebSocket.instances.at(-1)!.triggerClose();
    }
    expect(client.getStatus().nextAttemptAt! - Date.now())
      .toBeGreaterThan(RECONNECT_MAX_LOCAL_MS / 2);

    // One connection that actually served, then dropped.
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
    const stable = MockWebSocket.instances.at(-1)!;
    stable.acceptOpen();
    stable.pushFrame({ type: 'replay' });
    await vi.advanceTimersByTimeAsync(BACKOFF_RESET_AFTER_MS);
    stable.triggerClose();

    const snap = client.getStatus();
    expect(snap.nextAttemptAt).not.toBeNull();
    expect(snap.nextAttemptAt! - Date.now()).toBeLessThanOrEqual(RECONNECT_INITIAL_MS);

    client.close();
  });

  // A restarted backend answers the stale token with a refusal, not a
  // dead socket: the loop would otherwise show "Reconnecting…" forever
  // while every attempt is structurally doomed. On a session that cannot
  // mint a new token the refusal is TERMINAL — the ladder stops.
  it('asks a refused paired device to pair instead of reopening a share link', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => { throw new BootstrapRejectedError(404, true); },
      loopbackOrigin: () => false,
    });
    await expect(client.callByID(1, [])).rejects.toBeInstanceOf(DisconnectedError);
    expect(client.getStatus().status).toBe('pairing-required');
    client.close();
  });

  it('latches pairing-required immediately without dialing unpaired when mintDialTicket proves a paired session dead', async () => {
    vi.useFakeTimers();
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    localStorage.setItem(
      'agent-overflow:deviceSession',
      JSON.stringify({
        sessionId: 'sess-dead',
        credential: 'cred-dead',
        expiresAtMs: Date.now() + 60_000,
        refreshSecret: 'refresh-dead',
        refreshRecovery: false,
      }),
    );
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        if (String(url).endsWith('/auth/token')) {
          return new Response(JSON.stringify({ reason: 'expired_session' }), { status: 401 });
        }
        return new Response('not found', { status: 404 });
      }),
    );

    try {
      const client = createWSClient({
        WebSocketCtor: FakeCtor,
        bootstrap: async () => ({ wsUrl: 'wss://mac.tailnet.ts.net/ws', remote: true }),
        loopbackOrigin: () => false,
      });
      client.subscribe('x', () => {});
      await vi.advanceTimersByTimeAsync(0);

      expect(hasPairedSession()).toBe(false);
      expect(client.getStatus()).toEqual({ status: 'pairing-required', nextAttemptAt: null });
      expect(MockWebSocket.instances).toHaveLength(0);
      client.close();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('latches pairing-required on bootstrap refusal after a known remote off-host manifest, while loopback --connect stays unauthorized', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});

    // 1. Off-host browser that previously saw remote: true, then lost its session
    //    (e.g. cleared in another tab) and hits a bootstrap 404 on reconnect.
    localStorage.setItem(
      'agent-overflow:deviceSession',
      JSON.stringify({
        sessionId: 'sess-1',
        credential: 'cred-1',
        expiresAtMs: Date.now() + 60_000,
        refreshSecret: 'refresh-1',
      }),
    );
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response(JSON.stringify({ ticket: 'tik-1' }), { status: 200 })),
    );
    try {
      const fetchSpy = vi
        .fn<() => Promise<{ wsUrl: string; remote?: boolean }>>()
        .mockResolvedValueOnce({ wsUrl: 'wss://mac.tailnet.ts.net/ws', remote: true })
        .mockRejectedValue(new BootstrapRejectedError(404, false));

      const remoteClient = createWSClient({
        WebSocketCtor: FakeCtor,
        bootstrap: fetchSpy,
        loopbackOrigin: () => false,
      });
      remoteClient.subscribe('x', () => {});
      await vi.advanceTimersByTimeAsync(0);
      MockWebSocket.instances[0]!.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      expect(remoteClient.getStatus().status).toBe('connected');

      // Another tab clears the paired session and the backend closes the socket
      // with session-ended (which drops the cached bootstrap).
      clearPairedSession();
      MockWebSocket.instances[0]!.pushFrame({
        type: 'session-ended',
        error: { code: 'auth_failed', reason: 'revoked_session', message: 'revoked' },
      });
      await vi.advanceTimersByTimeAsync(250);
      expect(remoteClient.getStatus().status).toBe('pairing-required');
      remoteClient.close();

      // 2. Loopback --connect stub also receives remote: true, but its origin is
      //    loopback; a refused upstream bootstrap still latches unauthorized.
      const stubFetch = vi
        .fn<() => Promise<{ wsUrl: string; remote?: boolean }>>()
        .mockResolvedValueOnce({ wsUrl: 'ws://127.0.0.1:9999/ws', remote: true })
        .mockRejectedValue(new BootstrapRejectedError(404, false));
      const stubClient = createWSClient({
        WebSocketCtor: FakeCtor,
        bootstrap: stubFetch,
        loopbackOrigin: () => true,
      });
      stubClient.subscribe('x', () => {});
      await vi.advanceTimersByTimeAsync(0);
      const stubWs = MockWebSocket.instances.at(-1)!;
      stubWs.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      stubWs.pushFrame({
        type: 'session-ended',
        error: { code: 'auth_failed', reason: 'revoked_session', message: 'revoked' },
      });
      await vi.advanceTimersByTimeAsync(250);
      expect(stubClient.getStatus().status).toBe('unauthorized');
      stubClient.close();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('latches a terminal pairing-required state on a bare non-loopback refusal and stops retrying', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});

    const fetchSpy = vi
      .fn<() => Promise<{ wsUrl: string; token: string }>>()
      // Transient first (server up, manifest gated) — that one must keep
      // the ordinary loop — then the refusal.
      .mockRejectedValueOnce(new Error('bootstrap fetch failed: HTTP 503'))
      .mockRejectedValue(new BootstrapRejectedError(404));

    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: fetchSpy,
      // Bare or bookmarked off-host URL: this session never got a manifest,
      // so the non-loopback document origin tells us pairing/passkey is required.
      loopbackOrigin: () => false,
    });
    client.subscribe('x', () => {});

    await vi.advanceTimersByTimeAsync(0);
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    expect(client.getStatus().status).toBe('reconnecting');

    // attempt=0 backoff is 250 * 0.5 = 125ms.
    await vi.advanceTimersByTimeAsync(150);
    expect(fetchSpy).toHaveBeenCalledTimes(2);
    expect(client.getStatus()).toEqual({ status: 'pairing-required', nextAttemptAt: null });

    // Terminal: minutes of wall clock produce no further attempt and no
    // socket. This is the whole point — a phone on the couch must not
    // keep dialling a server that will refuse it identically forever.
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(fetchSpy).toHaveBeenCalledTimes(2);
    expect(MockWebSocket.instances).toHaveLength(0);
    expect(client.getStatus().status).toBe('pairing-required');

    client.close();
  });

  // Passive demand must not defeat the stop: an RPC issued while
  // latched is refused locally rather than turning the dead ladder into
  // one bootstrap fetch per caller.
  it('refuses RPCs without a network fetch while the credential is dead', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});

    const fetchSpy = vi
      .fn<() => Promise<{ wsUrl: string; token: string }>>()
      .mockRejectedValue(new BootstrapRejectedError(401));

    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: fetchSpy,
      loopbackOrigin: () => false,
    });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().status).toBe('pairing-required');
    expect(fetchSpy).toHaveBeenCalledTimes(1);

    const call = client.callByName('App.Anything', []);
    await expect(call).rejects.toBeInstanceOf(DisconnectedError);
    expect(fetchSpy).toHaveBeenCalledTimes(1);

    client.close();
  });

  // Transitions on the latch itself: a manual Retry un-latches (one
  // attempt, user-initiated), a second refusal re-latches, and a served
  // manifest recovers. State coverage is not transition coverage.
  it('un-latches on manual retry and re-latches when the refusal repeats', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});

    const fetchSpy = vi
      .fn<() => Promise<{ wsUrl: string; token: string }>>()
      .mockRejectedValueOnce(new BootstrapRejectedError(404))
      .mockRejectedValueOnce(new BootstrapRejectedError(404))
      .mockResolvedValue({ wsUrl: 'ws://example/ws', token: 'fresh' });

    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: fetchSpy,
      loopbackOrigin: () => false,
    });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().status).toBe('pairing-required');

    // on -> off -> on: retry attempts exactly once and re-latches.
    client.triggerReconnect();
    await vi.advanceTimersByTimeAsync(0);
    expect(fetchSpy).toHaveBeenCalledTimes(2);
    expect(client.getStatus().status).toBe('pairing-required');
    await vi.advanceTimersByTimeAsync(60_000);
    expect(fetchSpy).toHaveBeenCalledTimes(2);

    // on -> off, this time with a server willing to serve us.
    client.triggerReconnect();
    await vi.advanceTimersByTimeAsync(0);
    expect(fetchSpy).toHaveBeenCalledTimes(3);
    expect(client.getStatus().status).toBe('reconnecting');
    MockWebSocket.instances.at(-1)!.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().status).toBe('connected');

    client.close();
  });

  // Transition the other way: a healthy remote session whose backend
  // restarts must ENTER the terminal state, not stay in 'reconnecting'.
  it('enters the terminal state when a live remote session\'s backend restarts', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});

    const fetchSpy = vi
      .fn<() => Promise<{ wsUrl: string; token: string; remote?: boolean }>>()
      // `remote: true` is the server's own pre-upgrade verdict — this
      // session's locality is known from the manifest, not the origin.
      .mockResolvedValueOnce({ wsUrl: 'ws://example/ws', token: 't', remote: true })
      .mockRejectedValue(new BootstrapRejectedError(404));

    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: fetchSpy,
      loopbackOrigin: () => true,
    });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    MockWebSocket.instances[0]!.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().status).toBe('connected');

    // Backend restarts: the socket dies, and every attempt from here
    // dies before open until the cached bootstrap is invalidated and
    // the refetch surfaces the refusal.
    MockWebSocket.instances[0]!.triggerClose();
    expect(client.getStatus().status).toBe('reconnecting');
    for (let i = 0; i < BOOTSTRAP_INVALIDATE_AFTER_FAILURES; i++) {
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_REMOTE_MS);
      MockWebSocket.instances.at(-1)!.triggerClose();
    }
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_REMOTE_MS);
    // The refetch happened (bootstrap-cache invalidation) and the
    // refusal it surfaced is what the user now sees. Later attempts
    // cascade inside this window — the count is a floor, not a total.
    expect(fetchSpy.mock.calls.length).toBeGreaterThanOrEqual(2);
    expect(client.getStatus()).toEqual({ status: 'unauthorized', nextAttemptAt: null });

    const socketsAtLatch = MockWebSocket.instances.length;
    const fetchesAtLatch = fetchSpy.mock.calls.length;
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(MockWebSocket.instances).toHaveLength(socketsAtLatch);
    expect(fetchSpy.mock.calls.length).toBe(fetchesAtLatch);

    client.close();
  });

  // Requirement the other side of the gate protects: the embedded
  // webview loads from loopback and is handed a live token by the shell
  // that owns the backend. It must never be told to "reopen the share
  // link" — there is no share link — so a refusal there stays an
  // ordinary retry.
  it('never latches for a loopback session', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});

    const fetchSpy = vi
      .fn<() => Promise<{ wsUrl: string; token: string }>>()
      .mockRejectedValueOnce(new BootstrapRejectedError(404))
      .mockRejectedValueOnce(new BootstrapRejectedError(404))
      .mockResolvedValue({ wsUrl: 'ws://example/ws', token: 't' });

    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: fetchSpy,
      loopbackOrigin: () => true,
    });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().status).toBe('reconnecting');

    // The ladder keeps climbing through the refusals and recovers on
    // its own when the local backend finishes coming back up.
    await vi.advanceTimersByTimeAsync(150);
    expect(client.getStatus().status).toBe('reconnecting');
    await vi.advanceTimersByTimeAsync(300);
    expect(fetchSpy.mock.calls.length).toBeGreaterThanOrEqual(3);
    expect(MockWebSocket.instances).toHaveLength(1);
    MockWebSocket.instances[0]!.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().status).toBe('connected');

    client.close();
  });

  // The WSL relay tears sockets down with 1005 and a minimised WebView2
  // gets suspended out from under its connection; neither is an auth
  // failure. Same backend, same token, recovery must be silent.
  //
  // Both of those pages load from loopback and reach a backend the
  // manifest calls remote (the `--connect` stub's `remote` describes its
  // UPSTREAM), which is the shape driven here.
  it('rides out a relay teardown on a remote session without latching', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});

    const fetchSpy = vi
      .fn<() => Promise<{ wsUrl: string; token: string; remote?: boolean }>>()
      .mockResolvedValue({ wsUrl: 'ws://example/ws', token: 'same-token', remote: true });

    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: fetchSpy,
      loopbackOrigin: () => true,
    });
    const seen: string[] = [];
    client.onStatusChange((snap) => seen.push(snap.status));
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    MockWebSocket.instances[0]!.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    // 1005: closed with no close frame — the intermediary-teardown
    // signature (internal/transport/AGENTS.md §Keepalive).
    MockWebSocket.instances[0]!.triggerClose(1005);
    // Two pre-open deaths force a bootstrap refetch; the server is the
    // same one, so the manifest comes back clean and nothing latches.
    for (let i = 0; i < BOOTSTRAP_INVALIDATE_AFTER_FAILURES; i++) {
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_REMOTE_MS);
      MockWebSocket.instances.at(-1)!.triggerClose(1005);
    }
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_REMOTE_MS);
    expect(fetchSpy.mock.calls.length).toBeGreaterThanOrEqual(2);
    MockWebSocket.instances.at(-1)!.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    expect(client.getStatus().status).toBe('connected');
    expect(seen).not.toContain('unauthorized');

    client.close();
  });

  // An unreachable backend throws a network error, which proves nothing
  // about the token. That loop must keep running forever.
  it('keeps retrying a network-down remote session and never latches', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});

    const fetchSpy = vi
      .fn<() => Promise<{ wsUrl: string; token: string }>>()
      .mockRejectedValue(new TypeError('Failed to fetch'));

    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: fetchSpy,
      loopbackOrigin: () => false,
    });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().status).toBe('reconnecting');

    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(fetchSpy.mock.calls.length).toBeGreaterThan(5);
    expect(client.getStatus().status).toBe('reconnecting');
    expect(client.getStatus().nextAttemptAt).not.toBeNull();

    client.close();
  });

  // The second terminal state. The backend opens a `/ws` upgrade for an
  // off-host peer only when the upgrade NAMES a live session, so a page
  // whose socket would arrive that way while holding no paired session
  // has nothing to dial with. It must say what to do instead of climbing
  // a ladder of doomed sockets.
  //
  // The three inputs are asserted separately below, because each one
  // alone would decide this wrongly for a page that really works.
  it('latches a pairing prompt for a networked page holding no paired session', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    localStorage.clear();

    const fetchSpy = vi
      .fn<() => Promise<{ wsUrl: string; token: string; remote?: boolean }>>()
      .mockResolvedValue({ wsUrl: 'ws://example/ws', token: 't', remote: true });

    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: fetchSpy,
      loopbackOrigin: () => false,
    });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);

    // The manifest SERVED — the page loads and the person can act — and
    // no socket was opened to learn the upgrade would be refused.
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    expect(client.getStatus()).toEqual({ status: 'pairing-required', nextAttemptAt: null });
    expect(MockWebSocket.instances).toHaveLength(0);

    // Terminal, on the same terms as the refused credential: waiting
    // pairs no device, so minutes of wall clock buy nothing.
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    expect(MockWebSocket.instances).toHaveLength(0);

    // Passive demand must not restart the ladder either.
    const call = client.callByName('App.Anything', []);
    await expect(call).rejects.toBeInstanceOf(DisconnectedError);
    expect(fetchSpy).toHaveBeenCalledTimes(1);

    client.close();
  });

  // The pairing latch's second cause. A phone's saved certificate trust
  // for a computer is consulted before any request is addressed at it
  // (native/networkTrust.certificatePin, on the manifest fetch and the
  // dial alike), and an unreadable store throws rather than falling back
  // to WebPKI. No retry reads it back — pairing again is the one action
  // that rewrites it — so the ladder stops on the sentence a never-paired
  // page gets, instead of showing "Reconnecting…" forever.
  it('latches the pairing prompt when this device’s saved trust for the computer is unreadable', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    localStorage.clear();

    const fetchSpy = vi
      .fn<() => Promise<{ wsUrl: string; token: string }>>()
      .mockRejectedValue(new DamagedTrustError());
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: fetchSpy,
      loopbackOrigin: () => false,
    });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);

    expect(fetchSpy).toHaveBeenCalledTimes(1);
    expect(client.getStatus()).toEqual({ status: 'pairing-required', nextAttemptAt: null });
    expect(MockWebSocket.instances).toHaveLength(0);

    // Terminal: minutes of wall clock read nothing back.
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(fetchSpy).toHaveBeenCalledTimes(1);

    // A caller is told which condition it is, and does not restart the
    // ladder by asking.
    await expect(client.callByName('App.Anything', [])).rejects.toMatchObject({
      reason: 'pairing-required',
      message: disconnectSentence('pairing-required', ''),
      diagnostic: expect.stringMatching(/Pair the computer again/),
    });
    expect(fetchSpy).toHaveBeenCalledTimes(1);

    // The banner's Retry is a person acting: one attempt, and the same
    // verdict while the store is still unreadable.
    client.triggerReconnect();
    await vi.advanceTimersByTimeAsync(0);
    expect(fetchSpy).toHaveBeenCalledTimes(2);
    expect(client.getStatus()).toEqual({ status: 'pairing-required', nextAttemptAt: null });

    // Pairing again rewrote the store: the next Retry gets past the
    // condition and dials.
    fetchSpy.mockResolvedValue({ wsUrl: 'ws://example/ws', token: 't' });
    client.triggerReconnect();
    await vi.advanceTimersByTimeAsync(0);
    expect(fetchSpy).toHaveBeenCalledTimes(3);
    expect(MockWebSocket.instances).toHaveLength(1);
    MockWebSocket.instances[0]!.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().status).toBe('connected');

    client.close();
  });

  // Term 1 of the rule: `remote` is the backend's own verdict on THIS
  // page's peer. A networked page against a backend that reads it as
  // loopback — Tailscale Serve, a same-host reverse proxy — has a socket
  // that opens, so the origin alone must not latch it.
  it('does not ask a page to pair when the backend reads its peer as local', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    localStorage.clear();

    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'ws://example/ws', token: 't' }),
      loopbackOrigin: () => false,
    });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    MockWebSocket.instances[0]!.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    expect(client.getStatus().status).toBe('connected');
    client.close();
  });

  // Term 2: the `--connect` stub's page is served from a loopback
  // listener on this machine while its manifest's `remote` describes the
  // UPSTREAM it carries the socket to. Latching on the manifest alone
  // would strand a desktop window behind a pairing prompt for a device
  // that IS the host.
  it('does not ask a loopback page to pair when the manifest names a remote backend', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    localStorage.clear();

    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'ws://example/ws', token: 't', remote: true }),
      loopbackOrigin: () => true,
    });
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    MockWebSocket.instances[0]!.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    expect(client.getStatus().status).toBe('connected');
    client.close();
  });

  // Term 3, and the state this whole path exists to let a person reach:
  // the same networked page once it holds a paired session dials exactly
  // as before, naming that session with a ticket.
  it('dials a networked page normally once it holds a paired session', async () => {
    localStorage.clear();
    try {
      const grant = async () =>
        new Response(
          JSON.stringify({
            sessionId: 'sess-1',
            credential: 'cred-1',
            expiresAtMs: Date.now() + 900_000,
          }),
          { status: 200 },
        );
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: 'http://example', token: 'link-token' },
        'Test browser',
        grant as unknown as typeof fetch,
      );
      vi.stubGlobal(
        'fetch',
        vi.fn(async () => new Response(JSON.stringify({ ticket: 'tik-p' }), { status: 200 })),
      );

      const client = createWSClient({
        WebSocketCtor: FakeCtor,
        bootstrap: async () => ({ wsUrl: 'ws://example/ws', token: 't', remote: true }),
        loopbackOrigin: () => false,
      });
      const seen: string[] = [];
      client.onStatusChange((snap) => seen.push(snap.status));
      client.subscribe('x', () => {});
      await vi.waitFor(() => expect(MockWebSocket.instances).toHaveLength(1));

      const url = new URL(MockWebSocket.instances[0]!.url);
      expect(url.searchParams.get('ticket')).toBe('tik-p');
      MockWebSocket.instances[0]!.acceptOpen();
      await flushMicrotasks();

      expect(client.getStatus().status).toBe('connected');
      expect(seen).not.toContain('pairing-required');
      client.close();
    } finally {
      clearPairedSession();
      vi.unstubAllGlobals();
    }
  });

  // The door's transition, not just its on-state: pairing from the
  // latched page must produce a live connection without a reload, which
  // is the only remedy the banner offers.
  it('un-latches the pairing prompt when the device pairs', async () => {
    localStorage.clear();
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    try {
      const client = createWSClient({
        WebSocketCtor: FakeCtor,
        bootstrap: async () => ({ wsUrl: 'ws://example/ws', token: 't', remote: true }),
        loopbackOrigin: () => false,
      });
      client.subscribe('x', () => {});
      await vi.waitFor(() =>
        expect(client.getStatus().status).toBe('pairing-required'),
      );
      expect(MockWebSocket.instances).toHaveLength(0);

      const grant = async () =>
        new Response(
          JSON.stringify({
            sessionId: 'sess-1',
            credential: 'cred-1',
            expiresAtMs: Date.now() + 900_000,
          }),
          { status: 200 },
        );
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: 'http://example', token: 'link-token' },
        'Test browser',
        grant as unknown as typeof fetch,
      );
      vi.stubGlobal(
        'fetch',
        vi.fn(async () => new Response(JSON.stringify({ ticket: 'tik-r' }), { status: 200 })),
      );
      client.redialAfterPairing();

      await vi.waitFor(() => expect(MockWebSocket.instances).toHaveLength(1));
      MockWebSocket.instances[0]!.acceptOpen();
      await flushMicrotasks();
      expect(client.getStatus().status).toBe('connected');

      client.close();
    } finally {
      clearPairedSession();
      vi.unstubAllGlobals();
    }
  });

  it('reports a pre-socket outage once, then summarizes it on reconnect', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    vi.spyOn(console, 'info').mockImplementation(() => {});

    const fetchSpy = vi
      .fn<() => Promise<{ wsUrl: string; token: string }>>()
      .mockRejectedValueOnce(new Error('bootstrap fetch failed: HTTP 503'))
      .mockRejectedValueOnce(new Error('bootstrap fetch failed: HTTP 503'))
      .mockImplementation(bootstrap);
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap: fetchSpy });
    const diagnostics: Array<{ message: string; detail?: string }> = [];
    client.setDiagnosticsSink((message, detail) => diagnostics.push({ message, detail }));
    // Several subscribers: each is live demand, none is a reporter.
    client.subscribe('x', () => {});
    client.subscribe('y', () => {});
    client.subscribe('z', () => {});
    await vi.advanceTimersByTimeAsync(0);
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    expect(MockWebSocket.instances).toHaveLength(0);
    // attempt=0 backoff is 250 * 0.5 = 125ms; attempt=1 is 250ms.
    await vi.advanceTimersByTimeAsync(150);
    expect(fetchSpy).toHaveBeenCalledTimes(2);
    await vi.advanceTimersByTimeAsync(300);
    expect(fetchSpy).toHaveBeenCalledTimes(3);
    expect(MockWebSocket.instances).toHaveLength(1);
    MockWebSocket.instances[0]!.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    const preparation = warn.mock.calls.filter((call) => call[0] === 'wsClient: connection preparation failed');
    expect(preparation).toHaveLength(1);
    expect(warn.mock.calls.some((call) => String(call[0]).includes('ensureConnected'))).toBe(false);
    expect(diagnostics).toEqual([
      { message: 'transport: connection preparation failed', detail: 'bootstrap fetch failed: HTTP 503' },
      { message: 'transport: reconnected after outage', detail: expect.stringMatching(/^down \d+\.\ds, no socket opened, 2 failed attempts$/) },
    ]);
    expect(client.getStatus().status).toBe('connected');

    client.close();
  });

  it('reports an outage summary through the diagnostics sink on reconnect', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);

    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const diagnostics: Array<{ message: string; detail?: string }> = [];
    client.setDiagnosticsSink((message, detail) => diagnostics.push({ message, detail }));
    client.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    expect(diagnostics).toHaveLength(0);

    first.triggerClose();
    // One failed reconnect attempt, then a successful one.
    await vi.advanceTimersByTimeAsync(1_000);
    MockWebSocket.instances[1]!.triggerClose();
    await vi.advanceTimersByTimeAsync(1_000);
    MockWebSocket.instances[2]!.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    expect(diagnostics).toHaveLength(1);
    // Fixed message (the persistence layer dedupes by it); varying
    // numbers in detail, carrying the original close code (1006).
    expect(diagnostics[0]!.message).toBe('transport: reconnected after outage');
    expect(diagnostics[0]!.detail).toMatch(/^down \d+\.\ds, close code 1006, 1 failed attempts$/);

    client.close();
  });

  it('rejects matching pending RPC immediately on oversized frame (no 30s timeout wait)', async () => {
    // Regression guard: a frame that exceeds the cap used to be
    // silently dropped via console.warn, leaving the matching RPC
    // pending until its 30s timeout fired and the UI stuck in
    // `loading=true`. The handler now extracts the rpc id and rejects
    // immediately with a TransportError('frame_too_large').
    //
    // Production cap is 75 MiB (symmetric with the server's
    // DefaultReadLimit). Tests pin a 4 KiB cap so a single oversized
    // frame allocates kilobytes, not megabytes — the code path is the
    // same and the cap value isn't the contract under test.
    const testCap = 4 * 1024;
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap,
      maxFrameBytes: testCap,
    });

    const p = client.callByID(7, []);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    const id = ws.sent[1]!.id as string;

    // Synthesize an oversize frame whose `id` matches the pending
    // RPC's. Real-world cause: a heavy `result` payload (large
    // `items.meta` blob) crosses the cap.
    const filler = 'x'.repeat(testCap + 1);
    const oversized = `{"type":"rpc","id":"${id}","result":"${filler}"}`;
    expect(oversized.length).toBeGreaterThan(testCap);
    ws.pushRawText(oversized);

    let caught: unknown;
    try {
      await p;
    } catch (err) {
      caught = err;
    }
    expect(caught).toBeInstanceOf(TransportError);
    expect((caught as TransportError).code).toBe('frame_too_large');

    client.close();
  });

  it('rejects an oversized outbound RPC locally without sending it and keeps the shared socket alive for subsequent RPCs', async () => {
    const testCap = 4 * 1024;
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap,
      maxOutboundFrameBytes: testCap,
    });

    // Establish the shared socket with a normal RPC first.
    const firstPromise = client.callByID(7, ['small']);
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    const firstFrame = ws.sent.find((f) => f.type === 'rpc');
    expect(firstFrame).toBeDefined();
    ws.pushFrame({ type: 'rpc', id: firstFrame!.id as string, result: 'ok-1' });
    await expect(firstPromise).resolves.toBe('ok-1');

    // Exact boundary check: a frame of EXACTLY testCap bytes is sent and succeeds,
    // while testCap + 1 bytes is rejected locally without calling ws.send.
    const emptyFrameBytes = new TextEncoder().encode(
      JSON.stringify({ type: 'rpc', id: firstFrame!.id as string, params: [''], methodId: 8 }),
    ).byteLength;
    const exactFill = 'a'.repeat(testCap - emptyFrameBytes);
    const exactPromise = client.callByID(8, [exactFill]);
    await flushMicrotasks();
    const exactFrame = ws.sent.at(-1)!;
    expect(new TextEncoder().encode(JSON.stringify(exactFrame)).byteLength).toBe(testCap);
    ws.pushFrame({ type: 'rpc', id: exactFrame.id as string, result: 'ok-exact' });
    await expect(exactPromise).resolves.toBe('ok-exact');

    const sentCountBefore = ws.sent.length;
    // Exact testCap + 1 bytes: must reject locally without touching ws.send.
    let overByOne: unknown;
    try {
      await client.callByID(8, [exactFill + 'b']);
    } catch (err) {
      overByOne = err;
    }
    expect(overByOne).toBeInstanceOf(TransportError);
    expect((overByOne as TransportError).code).toBe('frame_too_large');
    expect(ws.sent.length).toBe(sentCountBefore);
    expect(ws.readyState).toBe(1);

    // A payload whose raw UTF-16 length is well below testCap (1024 chars),
    // but JSON escaping (`\u0001` = 6 bytes each -> > 6 KiB) pushes the
    // serialized frame over maxOutboundFrameBytes: must also reject locally
    // without writing to ws.send.
    let caught: unknown;
    try {
      await client.callByID(8, ['\x01'.repeat(1024)]);
    } catch (err) {
      caught = err;
    }
    expect(caught).toBeInstanceOf(TransportError);
    expect((caught as TransportError).code).toBe('frame_too_large');
    expect(ws.sent.length).toBe(sentCountBefore);
    expect(ws.readyState).toBe(1);

    // A following small RPC must succeed on the exact same WebSocket instance.
    const nextPromise = client.callByID(9, ['after']);
    await flushMicrotasks();
    expect(MockWebSocket.instances.length).toBe(1);
    expect(ws.sent.length).toBe(sentCountBefore + 1);
    const nextFrame = ws.sent.at(-1)!;
    ws.pushFrame({ type: 'rpc', id: nextFrame.id as string, result: 'ok-2' });
    await expect(nextPromise).resolves.toBe('ok-2');

    client.close();
  });

  it('dispatches each event in a batch frame to the correct channel subscriber', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const seenA: unknown[] = [];
    const seenB: unknown[] = [];
    client.subscribe('channel:a', (data) => seenA.push(data));
    client.subscribe('channel:b', (data) => seenB.push(data));

    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.pushFrame({
      type: 'batch',
      events: [
        { channel: 'channel:a', seq: 1, data: { v: 1 } },
        { channel: 'channel:b', seq: 1, data: { v: 2 } },
        { channel: 'channel:a', seq: 2, data: { v: 3 } },
      ],
    });

    expect(seenA).toEqual([{ v: 1 }, { v: 3 }]);
    expect(seenB).toEqual([{ v: 2 }]);

    client.close();
  });

  it('handles gap flags on individual batch entries', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    const gaps: unknown[] = [];
    client.subscribe('transport:gap', (data) => gaps.push(data));

    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    ws.pushFrame({
      type: 'batch',
      events: [
        { channel: 'channel:a', seq: 10, data: { v: 1 }, gap: true },
        { channel: 'channel:a', seq: 11, data: { v: 2 } },
      ],
    });

    expect(gaps).toEqual([{ channel: 'channel:a', seq: 10 }]);

    client.close();
  });

  it('updates lastSeqByChannel for batch entries on reconnect replay', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    client.subscribe('ch:x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const ws1 = MockWebSocket.instances[0]!;
    ws1.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    // Deliver events via a batch frame so lastSeqByChannel is populated.
    ws1.pushFrame({
      type: 'batch',
      events: [
        { channel: 'ch:x', seq: 5, data: {} },
        { channel: 'ch:y', seq: 3, data: {} },
      ],
    });

    // Disconnect and reconnect.
    ws1.triggerClose();
    await vi.advanceTimersByTimeAsync(125);

    expect(MockWebSocket.instances).toHaveLength(2);
    const ws2 = MockWebSocket.instances[1]!;
    ws2.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    // The replay frame should include seqs from the batch.
    const replay = ws2.sent.find(
      (f: Record<string, unknown>) => f.type === 'replay',
    ) as Record<string, unknown> | undefined;
    expect(replay).toBeDefined();
    const seqs = replay!.lastSeqByChannel as Record<string, number>;
    expect(seqs['ch:x']).toBe(5);
    expect(seqs['ch:y']).toBe(3);

    client.close();
    vi.useRealTimers();
  });

  // The backend judges every call on the session's current access
  // window, and an open socket outlives one. The client renews the stored
  // session before the window closes; a renewal extends the session row
  // the socket is keyed on, so nothing is re-dialled. Stops with the
  // client, so a closed page presents nothing again.
  it.each(['renewed', 'retryable', 'ended'] as const)('handles %s renewal while the socket is open', async (outcome) => {
    localStorage.clear();
    vi.useFakeTimers();
    try {
      const grant = (credential: string, refreshSecret: string, expiresInMs: number) => async () =>
        new Response(
          JSON.stringify({
            sessionId: 'sess-1',
            credential,
            expiresAtMs: Date.now() + expiresInMs,
            refreshSecret,
            refreshExpiresAtMs: Date.now() + 3600_000,
          }),
          { status: 200 },
        );
      // 85s: outside the one-minute renewal margin at the dial, inside it
      // one renewal tick later.
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: 'http://example', token: 'link-token' },
        'Test browser',
        grant('cred-1', 'refresh-1', 85_000) as unknown as typeof fetch,
      );
      const calls: string[] = [];
      const authFetch = vi.fn(async (path: string) => {
        calls.push(path);
        if (path === '/auth/token') {
          if (outcome === 'retryable') return new Response(JSON.stringify({ reason: 'temporarily_unavailable' }), { status: 503 });
          if (outcome === 'ended') return new Response(JSON.stringify({ reason: 'revoked_session' }), { status: 401 });
          return grant('cred-2', 'refresh-2', 900_000)();
        }
        return new Response(JSON.stringify({ ticket: 'tik-1' }), { status: 200 });
      });
      vi.stubGlobal('fetch', authFetch);

      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      const diagnostics = vi.fn();
      client.setDiagnosticsSink(diagnostics);
      void client.callByID(123, ['arg']).catch(() => {});
      await vi.waitFor(() => expect(MockWebSocket.instances).toHaveLength(1));
      MockWebSocket.instances[0]!.acceptOpen();
      await flushMicrotasks();
      expect(calls).toEqual(['/auth/ticket']);
      // A healthy socket answers the replay; one left pending is
      // force-reconnected at REPLAY_TIMEOUT_MS and would dial again.
      MockWebSocket.instances[0]!.pushFrame({ type: 'replay' });

      // Keep the socket alive with server heartbeats while advancing to the renewal tick.
      for (let left = SESSION_RENEWAL_CHECK_INTERVAL_MS; left > 0;) {
        const step = Math.min(left, 15_000);
        await vi.advanceTimersByTimeAsync(step);
        left -= step;
        if (MockWebSocket.instances[0]!.readyState === 1) MockWebSocket.instances[0]!.pushFrame({ type: 'ping' });
      }
      await vi.waitFor(() => expect(calls).toEqual(['/auth/ticket', '/auth/token']));
      expect(client.getStatus().status).toBe(outcome === 'ended' ? 'pairing-required' : 'connected');
      expect(hasPairedSession()).toBe(outcome !== 'ended');
      if (outcome === 'renewed') {
        expect((await pairedSessionHeaders())['X-AO-Session']).toBe('cred-2');
        expect(diagnostics).not.toHaveBeenCalled();
      } else if (outcome === 'retryable') {
        expect((await pairedSessionHeaders())['X-AO-Session']).toBe('cred-1');
        expect(diagnostics).toHaveBeenCalledWith('transport: paired session renewal did not land');
      } else {
        expect(MockWebSocket.instances[0]!.readyState).toBe(3);
      }
      await vi.advanceTimersByTimeAsync(SESSION_RENEWAL_CHECK_INTERVAL_MS);
      const expectedCalls = outcome === 'retryable' ? 3 : 2;
      expect(calls).toHaveLength(expectedCalls);

      client.close();
      await vi.advanceTimersByTimeAsync(900_000);
      expect(calls).toHaveLength(expectedCalls);
      expect(MockWebSocket.instances).toHaveLength(1);
    } finally {
      clearPairedSession();
      vi.unstubAllGlobals();
    }
  });

  // The paired-device dial: a browser that holds its session credential
  // in script (it arrived in the /auth/pair response body, not as a
  // cookie) names its session through a fresh single-use ticket on the
  // upgrade URL. Every other test in this file dials unpaired and pins
  // the converse: no ticket parameter, no /auth fetch.
  it('names a paired session on the upgrade via a fresh ticket', async () => {
    localStorage.clear();
    try {
      const grant = async () =>
        new Response(
          JSON.stringify({
            sessionId: 'sess-1',
            credential: 'cred-1',
            expiresAtMs: Date.now() + 900_000,
          }),
          { status: 200 },
        );
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: 'http://example', token: 'link-token' },
        'Test browser',
        grant as unknown as typeof fetch,
      );
      const ticketFetch = vi.fn(
        async () => new Response(JSON.stringify({ ticket: 'tik-9' }), { status: 200 }),
      );
      vi.stubGlobal('fetch', ticketFetch);

      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      void client.callByID(123, ['arg']).catch(() => {});
      await vi.waitFor(() => expect(MockWebSocket.instances).toHaveLength(1));

      expect(ticketFetch).toHaveBeenCalledWith('/auth/ticket', expect.anything());
      const url = new URL(MockWebSocket.instances[0]!.url);
      expect(url.searchParams.get('ticket')).toBe('tik-9');
      client.close();
    } finally {
      clearPairedSession();
      vi.unstubAllGlobals();
    }
  });

  // A paired session with no ticket must FAIL the dial, never dial
  // bare: on a browser that also holds the local page cookie, a bare
  // dial admits this screen as the LOCAL channel — a socket revoking
  // the paired device would never reach.
  it('fails the dial rather than fall back to the page cookie while the session is unproven', async () => {
    localStorage.clear();
    try {
      const grant = async () =>
        new Response(
          JSON.stringify({
            sessionId: 'sess-1',
            credential: 'cred-1',
            expiresAtMs: Date.now() + 900_000,
          }),
          { status: 200 },
        );
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: 'http://example', token: 'link-token' },
        'Test browser',
        grant as unknown as typeof fetch,
      );
      // Every /auth call answers 503: the mint proves nothing either
      // way, so the stored session must survive and no socket may open.
      const downFetch = vi.fn(async () => new Response('', { status: 503 }));
      vi.stubGlobal('fetch', downFetch);

      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      void client.callByID(123, ['arg']).catch(() => {});
      await vi.waitFor(() => expect(downFetch).toHaveBeenCalled());
      await flushMicrotasks();

      expect(MockWebSocket.instances).toHaveLength(0);
      expect(hasPairedSession()).toBe(true);
      client.close();
    } finally {
      clearPairedSession();
      vi.unstubAllGlobals();
    }
  });

  // The socket that carried the pairing screen dialed before the
  // credential existed. Completing the flow re-dials so the upgrade
  // names the just-confirmed session instead of whatever the cookie did.
  it('redialAfterPairing moves an open bare socket onto a ticket dial', async () => {
    localStorage.clear();
    try {
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      void client.callByID(123, ['arg']).catch(() => {});
      await vi.waitFor(() => expect(MockWebSocket.instances).toHaveLength(1));
      const first = MockWebSocket.instances[0]!;
      expect(new URL(first.url).searchParams.get('ticket')).toBeNull();
      first.acceptOpen();
      await flushMicrotasks();

      const grant = async () =>
        new Response(
          JSON.stringify({
            sessionId: 'sess-1',
            credential: 'cred-1',
            expiresAtMs: Date.now() + 900_000,
          }),
          { status: 200 },
        );
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: 'http://example', token: 'link-token' },
        'Test browser',
        grant as unknown as typeof fetch,
      );
      const ticketFetch = vi.fn(
        async () => new Response(JSON.stringify({ ticket: 'tik-2' }), { status: 200 }),
      );
      vi.stubGlobal('fetch', ticketFetch);

      client.redialAfterPairing();
      await vi.waitFor(() => expect(MockWebSocket.instances).toHaveLength(2));
      expect(first.readyState).toBe(3);
      const url = new URL(MockWebSocket.instances[1]!.url);
      expect(url.searchParams.get('ticket')).toBe('tik-2');
      client.close();
    } finally {
      clearPairedSession();
      vi.unstubAllGlobals();
    }
  });

  // A dying socket's close event landing during the pre-socket stage of
  // a fresh connect must not queue a second attempt: the queued one would
  // dial a second socket beside the fresh attempt's. Driven through a
  // bare `ws.close()`, not the pairing redial: the redial detaches the
  // socket it retires, so that close never reaches the schedule.
  it('does not dial a second socket when a close lands mid-connect', async () => {
    localStorage.clear();
    try {
      const grant = async () =>
        new Response(
          JSON.stringify({
            sessionId: 'sess-1',
            credential: 'cred-1',
            expiresAtMs: Date.now() + 900_000,
          }),
          { status: 200 },
        );
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: 'http://example', token: 'link-token' },
        'Test browser',
        grant as unknown as typeof fetch,
      );
      // Only the SECOND mint stalls until released — that is the
      // pre-socket window of the connect attempt under test. Any later
      // mint answers at once, so a wrongly queued third attempt gets to
      // dial and the assertion below can see its socket.
      let releaseMint: (() => void) | null = null;
      let mints = 0;
      vi.stubGlobal(
        'fetch',
        vi.fn(async () => {
          mints += 1;
          if (mints === 2) {
            await new Promise<void>((resolve) => {
              releaseMint = resolve;
            });
          }
          return new Response(JSON.stringify({ ticket: `tik-${mints}` }), { status: 200 });
        }),
      );

      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      void client.callByID(123, ['arg']).catch(() => {});
      await vi.waitFor(() => expect(MockWebSocket.instances).toHaveLength(1));
      const first = MockWebSocket.instances[0]!;
      first.acceptOpen();
      await flushMicrotasks();

      // The client force-closes the socket (browser semantics: CLOSING
      // now, close event later), and fresh demand starts a connect that
      // stalls in its mint, before constructing a socket.
      first.deferClose = true;
      first.close();
      expect(first.readyState).toBe(2);
      void client.callByID(124, ['arg']).catch(() => {});
      await vi.waitFor(() => expect(mints).toBe(2));

      // The old socket's close arrives while that attempt is in flight.
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
      first.flushClose();
      await flushMicrotasks();

      // The stalled attempt proceeds and its socket opens.
      releaseMint!();
      await vi.advanceTimersByTimeAsync(1);
      await flushMicrotasks();
      expect(MockWebSocket.instances).toHaveLength(2);
      MockWebSocket.instances[1]!.acceptOpen();
      await flushMicrotasks();

      // No queued third attempt fires behind it (the ladder's first
      // delay is well under this window).
      await vi.advanceTimersByTimeAsync(500);
      expect(MockWebSocket.instances).toHaveLength(2);
      expect(MockWebSocket.instances[1]!.readyState).toBe(1);
      client.close();
    } finally {
      vi.useRealTimers();
      clearPairedSession();
      vi.unstubAllGlobals();
    }
  });

  // Staging the whole transition main.ts drives: the pairing screen
  // hands over, the redial retires the pre-pairing socket, and the app
  // mounts. Calls issued in that window never rode the retiring socket,
  // so its close must not fail them.
  it('does not reject calls issued while the pre-pairing socket is being retired', async () => {
    localStorage.clear();
    try {
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      void client.callByID(123, ['arg']).catch(() => {});
      await vi.waitFor(() => expect(MockWebSocket.instances).toHaveLength(1));
      const bare = MockWebSocket.instances[0]!;
      bare.acceptOpen();
      await flushMicrotasks();

      const grant = async () =>
        new Response(
          JSON.stringify({
            sessionId: 'sess-1',
            credential: 'cred-1',
            expiresAtMs: Date.now() + 900_000,
          }),
          { status: 200 },
        );
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: 'http://example', token: 'link-token' },
        'Test browser',
        grant as unknown as typeof fetch,
      );
      vi.stubGlobal(
        'fetch',
        vi.fn(async () => new Response(JSON.stringify({ ticket: 'tik-2' }), { status: 200 })),
      );

      // Browser semantics: close() moves the socket to CLOSING and the
      // close event lands later — during the redial's mint, which is
      // exactly the window the app used to mount into.
      bare.deferClose = true;
      const settled = client.redialAfterPairing();

      let bootRejection: unknown = null;
      const bootCall = client.callByID(456, ['boot']).catch((err: unknown) => {
        bootRejection = err;
        return null;
      });
      bare.flushClose();
      await flushMicrotasks();
      expect(bootRejection).toBeNull();

      await vi.waitFor(() => expect(MockWebSocket.instances).toHaveLength(2));
      const paired = MockWebSocket.instances[1]!;
      expect(new URL(paired.url).searchParams.get('ticket')).toBe('tik-2');
      paired.acceptOpen();
      await settled;

      // The redial resolved only once the ticketed socket was serving,
      // and the call made during the retirement rode it.
      expect(paired.readyState).toBe(1);
      const bootFrames = paired.sent.filter((frame) => frame.methodId === 456);
      expect(bootFrames).toHaveLength(1);
      paired.pushFrame({ type: 'rpc', id: bootFrames[0]!.id as string, result: 'ok' });
      await expect(bootCall).resolves.toBe('ok');
      expect(bootRejection).toBeNull();
      client.close();
    } finally {
      clearPairedSession();
      vi.unstubAllGlobals();
    }
  });

  // The app must mount even when the backend is not answering: its
  // reconnecting banner is the designed surface for that, and a pairing
  // screen that never handed over would be the worse answer.
  it('redialAfterPairing resolves when the dial cannot be made', async () => {
    localStorage.clear();
    try {
      const grant = async () =>
        new Response(
          JSON.stringify({
            sessionId: 'sess-1',
            credential: 'cred-1',
            expiresAtMs: Date.now() + 900_000,
          }),
          { status: 200 },
        );
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: 'http://example', token: 'link-token' },
        'Test browser',
        grant as unknown as typeof fetch,
      );
      // Every /auth call fails outright, so the mint proves nothing and
      // the dial refuses to fall back to a bare socket.
      vi.stubGlobal('fetch', vi.fn(async () => { throw new Error('offline'); }));

      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      await client.redialAfterPairing();

      expect(MockWebSocket.instances).toHaveLength(0);
      expect(hasPairedSession()).toBe(true);
      client.close();
    } finally {
      clearPairedSession();
      vi.unstubAllGlobals();
    }
  });

  it('redialAfterPairing refreshes scopes for the client backend rather than home', async () => {
    localStorage.clear();
    try {
      // Write directly to localStorage (bypassing storeSession's same-tab
      // notification) so scopes.ts stays stale until redialAfterPairing()
      // refreshes `this.backend`.
      localStorage.setItem(
        'agent-overflow:deviceSession:remote-b',
        JSON.stringify({
          sessionId: 'sess-remote',
          credential: 'cred-remote',
          expiresAtMs: Date.now() + 900_000,
          scopes: ['threads:read', 'git:operate'],
        }),
      );
      expect(grantedScopes('remote-b').source).toBe('unknown');
      vi.stubGlobal(
        'fetch',
        vi.fn(async () => new Response(JSON.stringify({ ticket: 'tk-remote', expiresAtMs: Date.now() + 60_000 }), { status: 200 })),
      );

      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap, backend: 'remote-b' });
      const pending = client.redialAfterPairing();
      await vi.waitFor(() => expect(MockWebSocket.instances.length).toBe(1));
      MockWebSocket.instances[0]!.acceptOpen();
      await pending;

      expect(grantedScopes('remote-b').source).toBe('paired-session');
      expect(hasScope('git:operate', 'remote-b')).toBe(true);
      expect(hasScope('settings:write', 'remote-b')).toBe(false);
      client.close();
    } finally {
      clearPairedSession('remote-b');
      vi.unstubAllGlobals();
    }
  });

  it('enters pairing-required on terminal dial-ticket rejection even on a loopback manifest', async () => {
    localStorage.clear();
    try {
      const grant = async () =>
        new Response(
          JSON.stringify({
            sessionId: 'sess-local',
            credential: 'cred-local',
            refreshSecret: 'ref-local',
            expiresAtMs: Date.now() + 900_000,
            scopes: ['threads:read'],
          }),
          { status: 200 },
        );
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: 'http://127.0.0.1:8080', token: 'link-token' },
        'Test browser',
        grant as unknown as typeof fetch,
      );
      // Ticket mint returns 401 -> renewal probes GET /auth/token (405) then
      // POST /auth/token returns 401 revoked_device -> { kind: 'ended' }.
      // Because bootstrap returns remote: false on loopback, pairingRequired(false)
      // is false; only the explicit ticketOutcome.kind === 'ended' branch latches
      // pairing-required and refuses to dial a bare socket.
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const url = String(input);
          if (url.endsWith('/auth/token') && (!init?.method || init.method === 'GET')) {
            return new Response('', { status: 405 });
          }
          return new Response(JSON.stringify({ reason: 'revoked_device' }), {
            status: 401,
            headers: { 'Content-Type': 'application/json' },
          });
        }),
      );

      const client = createWSClient({
        WebSocketCtor: FakeCtor,
        bootstrap: async () => ({ wsUrl: 'ws://127.0.0.1:8080/ws', remote: false }),
      });
      await expect(client.callByName('Ping', [])).rejects.toMatchObject({ reason: 'pairing-required', diagnostic: expect.stringMatching(/paired devices only/) });
      expect(client.getStatus().status).toBe('pairing-required');
      expect(MockWebSocket.instances).toHaveLength(0);
      expect(hasPairedSession()).toBe(false);
      client.close();
    } finally {
      clearPairedSession();
      vi.unstubAllGlobals();
    }
  });
});

// The client half of the lifecycle lease (internal/transport/lease.go).
//
// Coverage:
//   - a state is sent once and an identical one sends nothing
//   - a client that never leases puts NO lease byte on the wire, on the
//     first connection or any later one — the desktop and browser floor
//   - a state set while disconnected is retained and stated on open
//   - a non-active state is restated after every reconnect, and resuming
//     stops the restatement (the backend starts every connection active)
// The DORMANT end of the reconnect ladder.
//
// A ladder that has been failing for DORMANT_AFTER_MS is not measuring a
// relay flap any more: the backend is off, the machine is asleep, the phone
// left the network. Doubling forever answers that badly in both directions —
// an hour-long backoff leaves a backend that came back at minute six
// unnoticed until minute sixty, and thirty-second retries all night are a
// radio wake per attempt for nothing.
//
// So dormancy is a FLAT cadence and nothing else. It changes what this client
// DIALS; it changes nothing about what a connection carries, what any surface
// renders, or what is asked for — every demand path still probes at once, and
// the tests below are as much about that half as about the slow half.
describe('dormant reconnect ladder', () => {
  beforeEach(() => {
    MockWebSocket.reset();
    sessionStorage.clear();
    vi.useFakeTimers();
    // Longest jittered delay, so the climb below takes the fewest laps.
    vi.spyOn(Math, 'random').mockReturnValue(0.999);
    vi.spyOn(console, 'warn').mockImplementation(() => {});
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  // Climb the ladder on sockets that never open until the client is past
  // DORMANT_AFTER_MS, then fail once more — that last schedule is the one
  // that computes the dormant cadence.
  async function dormantClient() {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('thread:updated', () => {});
    await vi.advanceTimersByTimeAsync(0);

    const started = Date.now();
    while (Date.now() - started <= DORMANT_AFTER_MS) {
      MockWebSocket.instances.at(-1)!.triggerClose();
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
    }
    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);
    return client;
  }

  function nextAttemptIn(client: ReturnType<typeof createWSClient>): number | null {
    const at = client.getStatus().nextAttemptAt;
    return at === null ? null : at - Date.now();
  }

  it('climbs the ordinary ladder first, then flattens to one probe per DORMANT_PROBE_MS', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('thread:updated', () => {});
    await vi.advanceTimersByTimeAsync(0);

    // A few minutes short of the threshold this is an ordinary ladder: not
    // dormant, and capped by the local ceiling.
    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().dormant).toBe(false);
    expect(nextAttemptIn(client)!).toBeLessThanOrEqual(RECONNECT_MAX_LOCAL_MS);

    const started = Date.now();
    while (Date.now() - started <= DORMANT_AFTER_MS) {
      MockWebSocket.instances.at(-1)!.triggerClose();
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
    }
    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);

    const snap = client.getStatus();
    // Dormancy is an ordinary reconnecting status wearing a flag, never a
    // state of its own: a surface that does not read the flag is unchanged.
    expect(snap.status).toBe('reconnecting');
    expect(snap.dormant).toBe(true);
    // Never connected, so there is no last-seen moment to report.
    expect(snap.lastConnectedAt).toBeNull();
    expect(nextAttemptIn(client)!).toBeGreaterThanOrEqual(DORMANT_PROBE_MS);
    expect(nextAttemptIn(client)!).toBeLessThanOrEqual(DORMANT_PROBE_MS + DORMANT_PROBE_JITTER_MS);

    // FLAT, not exponential: the probe after this one is the same distance
    // away, which is what keeps a recovered backend from waiting an hour.
    const dialsBefore = MockWebSocket.instances.length;
    await vi.advanceTimersByTimeAsync(DORMANT_PROBE_MS + DORMANT_PROBE_JITTER_MS);
    expect(MockWebSocket.instances.length).toBe(dialsBefore + 1);
    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().dormant).toBe(true);
    expect(nextAttemptIn(client)!).toBeGreaterThanOrEqual(DORMANT_PROBE_MS);
    expect(nextAttemptIn(client)!).toBeLessThanOrEqual(DORMANT_PROBE_MS + DORMANT_PROBE_JITTER_MS);

    client.close();
  });

  it('ends the dormancy on a probe that connects and stays up', async () => {
    const client = await dormantClient();

    await vi.advanceTimersByTimeAsync(DORMANT_PROBE_MS + DORMANT_PROBE_JITTER_MS);
    const revived = MockWebSocket.instances.at(-1)!;
    revived.acceptOpen();
    revived.pushFrame({ type: 'replay' });
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().status).toBe('connected');
    // The open is the last moment bytes crossed on a socket that then sat
    // idle, which is what "last seen" reports.
    const seenAt = Date.now();

    // A connection that PROVED itself is what resets the ladder's age, on
    // the same evidence rule the backoff reset uses: an accept-then-die
    // socket must not talk the client out of its slow cadence.
    await vi.advanceTimersByTimeAsync(BACKOFF_RESET_AFTER_MS);
    revived.triggerClose();
    await vi.advanceTimersByTimeAsync(0);

    const snap = client.getStatus();
    expect(snap.status).toBe('reconnecting');
    expect(snap.dormant).toBe(false);
    expect(snap.lastConnectedAt).toBe(seenAt);
    expect(nextAttemptIn(client)!).toBeLessThanOrEqual(RECONNECT_INITIAL_MS);

    client.close();
  });

  it('keeps the dormancy through a probe that dies inside the stability window', async () => {
    const client = await dormantClient();

    await vi.advanceTimersByTimeAsync(DORMANT_PROBE_MS + DORMANT_PROBE_JITTER_MS);
    const flapping = MockWebSocket.instances.at(-1)!;
    flapping.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    await vi.advanceTimersByTimeAsync(BACKOFF_RESET_AFTER_MS - 1_000);
    flapping.triggerClose();
    await vi.advanceTimersByTimeAsync(0);

    // A backend that accepts and dies is the storm the ladder exists for;
    // treating it as recovery would put this client back on a 50ms retry.
    expect(client.getStatus().dormant).toBe(true);
    expect(nextAttemptIn(client)!).toBeGreaterThanOrEqual(DORMANT_PROBE_MS);

    client.close();
  });

  it('wakes the ladder on Retry, immediately and for good', async () => {
    const client = await dormantClient();
    const dialsBefore = MockWebSocket.instances.length;

    client.triggerReconnect();
    await flushMicrotasks();
    // No time advanced: a person pressing Retry is the clearest demand there
    // is, and it does not wait out the probe interval.
    expect(MockWebSocket.instances.length).toBe(dialsBefore + 1);

    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);
    // And the ladder's accumulated pessimism goes with it: this is an
    // ordinary first failure again, not a dormant client that dialled once.
    expect(client.getStatus().dormant).toBe(false);
    expect(nextAttemptIn(client)!).toBeLessThanOrEqual(RECONNECT_INITIAL_MS);

    client.close();
  });

  it('still enters dormancy after DORMANT_AFTER_MS despite periodic visibilitychange wakes', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('thread:updated', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    first.triggerClose();

    // Simulate switching windows every 2 minutes during a sustained outage:
    // each visibilitychange probes immediately without resetting ladderStartedAt,
    // so the client still becomes dormant once DORMANT_AFTER_MS has elapsed.
    const started = Date.now();
    let nextVisibilityAt = started + 2 * 60_000;
    while (Date.now() - started <= DORMANT_AFTER_MS) {
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
      if (Date.now() >= nextVisibilityAt) {
        nextVisibilityAt += 2 * 60_000;
        document.dispatchEvent(new Event('visibilitychange'));
        await flushMicrotasks();
      }
      MockWebSocket.instances.at(-1)!.triggerClose();
    }
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);

    expect(client.getStatus().dormant).toBe(true);
    expect(nextAttemptIn(client)!).toBeGreaterThanOrEqual(DORMANT_PROBE_MS);

    client.close();
  });

  it('probes once on visibilitychange when already dormant (rate-limited), and stays dormant if still offline', async () => {
    const client = await dormantClient();
    await vi.advanceTimersByTimeAsync(60_000);
    const dialsBefore = MockWebSocket.instances.length;

    document.dispatchEvent(new Event('visibilitychange'));
    await flushMicrotasks();
    expect(MockWebSocket.instances.length).toBe(dialsBefore + 1);
    expect(client.getStatus().dormant).toBe(true);

    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().dormant).toBe(true);
    expect(nextAttemptIn(client)!).toBeGreaterThanOrEqual(DORMANT_PROBE_MS);

    // A second visibilitychange moments later is rate-limited by the dormant rung.
    await vi.advanceTimersByTimeAsync(5_000);
    document.dispatchEvent(new Event('visibilitychange'));
    await flushMicrotasks();
    expect(MockWebSocket.instances.length).toBe(dialsBefore + 1);

    client.close();
  });

  it('resets dormancy when a wall-clock sleep gap is detected on visibilitychange or on the sleep-watch tick', async () => {
    // 1. Sleep gap detected immediately on visibilitychange (lid-open wake).
    const clientA = await dormantClient();
    const dialsA = MockWebSocket.instances.length;
    vi.setSystemTime(Date.now() + SLEEP_GAP_THRESHOLD_MS + 10_000);
    document.dispatchEvent(new Event('visibilitychange'));
    await flushMicrotasks();
    expect(MockWebSocket.instances.length).toBe(dialsA + 1);
    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);
    expect(clientA.getStatus().dormant).toBe(false);
    expect(nextAttemptIn(clientA)!).toBeLessThanOrEqual(RECONNECT_INITIAL_MS);
    clientA.close();

    // 2. Sleep gap detected on the 10s sleep-watch tick even without visibilitychange
    //    (e.g. AO was the frontmost window when the laptop lid closed).
    const clientB = await dormantClient();
    const dialsB = MockWebSocket.instances.length;
    vi.setSystemTime(Date.now() + SLEEP_GAP_THRESHOLD_MS + 10_000);
    await vi.advanceTimersByTimeAsync(SLEEP_WATCH_INTERVAL_MS);
    expect(MockWebSocket.instances.length).toBe(dialsB + 1);
    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);
    expect(clientB.getStatus().dormant).toBe(false);
    expect(nextAttemptIn(clientB)!).toBeLessThanOrEqual(RECONNECT_INITIAL_MS);
    clientB.close();
  });

  it('does not treat sub-threshold background-tab timer throttling (< SLEEP_GAP_THRESHOLD_MS) as sleep', async () => {
    const client = await dormantClient();
    const dialsBefore = MockWebSocket.instances.length;
    // Simulate a 60s hidden-tab timer throttle: below the 90s sleep threshold.
    vi.setSystemTime(Date.now() + 60_000);
    await vi.advanceTimersByTimeAsync(SLEEP_WATCH_INTERVAL_MS);
    expect(MockWebSocket.instances.length).toBe(dialsBefore);
    expect(client.getStatus().dormant).toBe(true);
    client.close();
  });

  it('resets the ladder on wake even when the overdue attempt timer fires before sleep-watch or visibilitychange', async () => {
    // Outage starts 1 minute before a 2-hour sleep. On wake, the queued attempt
    // timer is overdue and fires first while Wi-Fi is still down; without checking
    // the gap inside fire(), scheduleReconnect would see a 2-hour-old ladder and
    // go straight into 5-minute dormancy.
    const bootstrapSpy = vi
      .fn<(opts?: { probe?: boolean }) => Promise<{ wsUrl: string }>>()
      .mockRejectedValue(new Error('offline'));
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: bootstrapSpy,
      backend: 'remote-computer',
      loopbackOrigin: () => true,
    });
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    client.subscribe('thread:updated', () => {});
    await vi.advanceTimersByTimeAsync(0);
    // Advance 60s into the outage so a short backoff attempt (< 10s) is queued.
    await vi.advanceTimersByTimeAsync(60_000);
    const delayToNext = nextAttemptIn(client)!;
    expect(delayToNext).toBeLessThan(SLEEP_WATCH_INTERVAL_MS);

    // Jump wall clock by 2 hours (simulating OS suspend) and advance timers just
    // enough for the queued attempt timeout to fire before the 10s sleep watch.
    vi.setSystemTime(Date.now() + 2 * 60 * 60 * 1000);
    await vi.advanceTimersByTimeAsync(delayToNext);

    // The overdue attempt detected the sleep gap, forced a probe, and reset the
    // ladder so the post-failure schedule starts fresh instead of going dormant.
    expect(bootstrapSpy).toHaveBeenLastCalledWith({ probe: true });
    expect(client.getStatus().dormant).toBe(false);
    expect(nextAttemptIn(client)!).toBeLessThanOrEqual(RECONNECT_INITIAL_MS);

    client.close();
  });

  it('preserves pendingSleepWake across a hidden overdue attempt until the tab becomes visible', async () => {
    const client = await dormantClient();
    const visibilitySpy = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
    try {
      // Laptop sleeps for 2 hours while the tab is hidden; the 10s sleep watch and
      // an overdue attempt both run while hidden.
      vi.setSystemTime(Date.now() + 2 * 60 * 60 * 1000);
      await vi.advanceTimersByTimeAsync(DORMANT_PROBE_MS + 30_000);
      MockWebSocket.instances.at(-1)!.triggerClose();
      await vi.advanceTimersByTimeAsync(0);
      // Still dormant while hidden, with pendingSleepWake preserved.
      expect(client.getStatus().dormant).toBe(true);

      // User switches back to the tab: visibilitychange consumes pendingSleepWake
      // and resets the ladder immediately.
      visibilitySpy.mockReturnValue('visible');
      const dialsBefore = MockWebSocket.instances.length;
      document.dispatchEvent(new Event('visibilitychange'));
      await flushMicrotasks();
      expect(MockWebSocket.instances.length).toBe(dialsBefore + 1);
      MockWebSocket.instances.at(-1)!.triggerClose();
      await vi.advanceTimersByTimeAsync(0);
      expect(client.getStatus().dormant).toBe(false);
      expect(nextAttemptIn(client)!).toBeLessThanOrEqual(RECONNECT_INITIAL_MS);
    } finally {
      client.close();
    }
  });

  it('preserves a hidden resume or online signal across two short restore cycles even inside a demand floor', async () => {
    // Mirrors Windows WebView2 Resume() (fires `resume` while hidden, then shows
    // controller and fires `visibilitychange`) and Chrome frozen->hidden restore
    // after 45s (< 90s SLEEP_GAP_THRESHOLD_MS).
    const visibilitySpy = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible');
    for (const hiddenEvent of ['resume', 'online'] as const) {
      const client = await dormantClient();
      try {
        // Trigger a passive demand collapse so demandFloorMs (5m) is active.
        await vi.advanceTimersByTimeAsync(60_000);
        document.dispatchEvent(new Event('visibilitychange'));
        await flushMicrotasks();
        MockWebSocket.instances.at(-1)!.triggerClose();
        await vi.advanceTimersByTimeAsync(0);

        // Minimise / hide for 45s (below 90s sleep-gap threshold).
        visibilitySpy.mockReturnValue('hidden');
        await vi.advanceTimersByTimeAsync(45_000);

        const dialsBefore = MockWebSocket.instances.length;
        // Explicit wake arrives while still hidden: must not dial yet, but must be remembered.
        if (hiddenEvent === 'resume') {
          document.dispatchEvent(new Event('resume'));
        } else {
          window.dispatchEvent(new Event('online'));
        }
        await flushMicrotasks();
        expect(MockWebSocket.instances.length).toBe(dialsBefore);

        // Window becomes visible immediately after: wakes the ladder despite the demand floor.
        visibilitySpy.mockReturnValue('visible');
        document.dispatchEvent(new Event('visibilitychange'));
        await flushMicrotasks();
        expect(MockWebSocket.instances.length).toBe(dialsBefore + 1);
        MockWebSocket.instances.at(-1)!.triggerClose();
        await vi.advanceTimersByTimeAsync(0);
        expect(client.getStatus().dormant).toBe(false);
        expect(nextAttemptIn(client)!).toBeLessThanOrEqual(RECONNECT_INITIAL_MS);
      } finally {
        client.close();
      }
    }
  });

  it('notifyBackendReachable probes immediately without clearing terminal latches, resetting dormancy on failure, or dialing in background', async () => {
    // 1. Probes a dormant client immediately and preserves dormancy if the socket fails
    //    (prevents a /healthz-only flapping peer from resetting browser dormancy).
    const dormant = await dormantClient();
    const dialsBefore = MockWebSocket.instances.length;
    dormant.notifyBackendReachable();
    await flushMicrotasks();
    expect(MockWebSocket.instances.length).toBe(dialsBefore + 1);
    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);
    expect(dormant.getStatus().dormant).toBe(true);
    // And when the socket actually opens on a reachable probe, it connects immediately.
    dormant.notifyBackendReachable();
    await flushMicrotasks();
    MockWebSocket.instances.at(-1)!.acceptOpen();
    await flushMicrotasks();
    expect(dormant.getStatus().status).toBe('connected');
    dormant.close();

    // 2. Does not dial while native lease is background.
    const backgrounded = await dormantClient();
    backgrounded.setLease('background');
    const bgDials = MockWebSocket.instances.length;
    backgrounded.notifyBackendReachable();
    await flushMicrotasks();
    expect(MockWebSocket.instances.length).toBe(bgDials);
    backgrounded.close();

    // 3. Does not clear a terminal unauthorized latch.
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const refused = vi.fn<() => Promise<{ wsUrl: string }>>().mockRejectedValue(new BootstrapRejectedError(404));
    const locked = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: refused,
      backend: 'remote-computer',
      loopbackOrigin: () => true,
    });
    locked.subscribe('x', () => {});
    await vi.advanceTimersByTimeAsync(0);
    expect(locked.getStatus().status).toBe('unauthorized');
    locked.notifyBackendReachable();
    await vi.advanceTimersByTimeAsync(0);
    expect(locked.getStatus().status).toBe('unauthorized');
    expect(refused).toHaveBeenCalledTimes(1);
    locked.close();
  });

  it.each<readonly [string, () => void]>([
    ['network connectivity returns (online)', () => { window.dispatchEvent(new Event('online')); }],
    ['the page thaws (resume)', () => { document.dispatchEvent(new Event('resume')); }],
    ['the page restores from BFCache (persisted pageshow)', () => { window.dispatchEvent(Object.assign(new Event('pageshow'), { persisted: true })); }],
  ])('resets dormancy when %s', async (_name, dispatch) => {
    const client = await dormantClient();
    const dialsBefore = MockWebSocket.instances.length;

    dispatch();
    await flushMicrotasks();
    expect(MockWebSocket.instances.length).toBe(dialsBefore + 1);

    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().dormant).toBe(false);
    expect(nextAttemptIn(client)!).toBeLessThanOrEqual(RECONNECT_INITIAL_MS);

    client.close();
  });

  it('schedules no probe while backgrounded, and probes the moment it returns to the foreground', async () => {
    const client = await dormantClient();
    const dialsBefore = MockWebSocket.instances.length;

    client.setLease('background');
    const snap = client.getStatus();
    // Still dormant, still reconnecting — there is simply nothing scheduled,
    // which is what a null nextAttemptAt says.
    expect(snap.dormant).toBe(true);
    expect(snap.nextAttemptAt).toBeNull();

    await vi.advanceTimersByTimeAsync(6 * DORMANT_PROBE_MS);
    expect(MockWebSocket.instances.length).toBe(dialsBefore);

    client.setLease('active');
    await flushMicrotasks();
    // The cost of scheduling nothing while backgrounded is paid back here:
    // the app coming back is demand, so it dials now rather than at the end
    // of an interval nobody was waiting on.
    expect(MockWebSocket.instances.length).toBe(dialsBefore + 1);

    client.close();
  });

  it('probes at once when a pane opens, and stays dormant if that probe fails', async () => {
    const client = await dormantClient();
    // Some time later, long past the demand rate floor and long before the
    // scheduled probe.
    await vi.advanceTimersByTimeAsync(60_000);
    const dialsBefore = MockWebSocket.instances.length;

    // What opening a pane reaches: a fresh subscribe on this client.
    client.subscribe('git:status', () => {});
    await flushMicrotasks();
    expect(MockWebSocket.instances.length).toBe(dialsBefore + 1);

    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);
    // Demand COLLAPSES the wait; it does not reset the ladder. Otherwise a
    // remounting pane or a background poll could talk a genuinely
    // unreachable backend out of its slow cadence forever.
    expect(client.getStatus().dormant).toBe(true);
    expect(nextAttemptIn(client)!).toBeGreaterThanOrEqual(DORMANT_PROBE_MS);

    client.close();
  });

  it('probes at once for an RPC, and stays dormant if that probe fails', async () => {
    const client = await dormantClient();
    await vi.advanceTimersByTimeAsync(60_000);
    const dialsBefore = MockWebSocket.instances.length;

    const pending = client.callByID(123, []).catch(() => {});
    await flushMicrotasks();
    expect(MockWebSocket.instances.length).toBe(dialsBefore + 1);

    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().dormant).toBe(true);

    client.close();
    await pending;
  });

  it('holds the dormant cadence under a poll loop, not one dial per poll', async () => {
    const client = await dormantClient();
    const dialsBefore = MockWebSocket.instances.length;
    let failed = dialsBefore;

    // Half an hour of a background loader polling every thirty seconds,
    // with every probe it earns failing. This is the case dormancy exists
    // for: the machine is off and nothing the page does will change that.
    const polls: Promise<unknown>[] = [];
    for (let i = 0; i < 60; i += 1) {
      polls.push(client.callByID(500 + i, ['poll']).catch(() => {}));
      await vi.advanceTimersByTimeAsync(30_000);
      while (failed < MockWebSocket.instances.length) {
        MockWebSocket.instances[failed]!.triggerClose();
        failed += 1;
      }
    }

    // Sixty polls, and the cadence is still one probe per DORMANT_PROBE_MS:
    // demand may be the reason for a probe, never for the pace of them.
    const dials = MockWebSocket.instances.length - dialsBefore;
    expect(dials).toBeGreaterThanOrEqual(1);
    expect(dials).toBeLessThanOrEqual(8);
    expect(client.getStatus().dormant).toBe(true);

    client.close();
    await Promise.all(polls);
  });

  it('carries the last-seen moment into the dormant snapshot', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('thread:updated', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    const seenAt = Date.now();
    first.triggerClose();

    const started = Date.now();
    while (Date.now() - started <= DORMANT_AFTER_MS) {
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
      MockWebSocket.instances.at(-1)!.triggerClose();
    }
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);

    const snap = client.getStatus();
    expect(snap.dormant).toBe(true);
    // The banner's whole sentence: this is the moment it renders as
    // "Last seen 12m ago", and it is the LAST time bytes crossed rather
    // than the last dial.
    expect(snap.lastConnectedAt).toBe(seenAt);

    client.close();
  });

  // The regression this field's shape exists to prevent. `lastFrameAt` is
  // ALSO bumped by handleLifecycleResume, on a socket that may have been
  // half-open since the machine went to sleep. Deriving "last seen" from it
  // at close would date an overnight outage to the moment the lid opened,
  // and the banner would say the backend was there a minute ago.
  it('dates last-seen from the last real frame, not from a lifecycle resume', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('thread:updated', () => {});
    await vi.advanceTimersByTimeAsync(0);
    const first = MockWebSocket.instances[0]!;
    first.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    // One real frame, then a long silence in which nothing arrives.
    first.pushFrame({ type: 'event', channel: 'thread:updated', seq: 1, data: {} });
    await vi.advanceTimersByTimeAsync(0);
    const lastRealFrame = Date.now();

    await vi.advanceTimersByTimeAsync(6 * 60 * 60 * 1000);
    // The page thaws. The socket still reads as OPEN, so the resume refreshes
    // the watchdog's clock — and must not touch last-seen.
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(0);
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(0);

    expect(client.getStatus().lastConnectedAt).toBe(lastRealFrame);

    client.close();
  });
});

describe('lease frame', () => {
  beforeEach(() => {
    MockWebSocket.reset();
    sessionStorage.clear();
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  function leaseFrames(ws: MockWebSocket): Array<Record<string, unknown>> {
    return ws.sent.filter((frame) => frame.type === 'lease');
  }

  async function connectedClient() {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('thread:updated', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    return { client, ws };
  }

  it('states a background lease once and dedups a repeat', async () => {
    const { client, ws } = await connectedClient();

    client.setLease('background');
    client.setLease('background');
    expect(leaseFrames(ws)).toEqual([{ type: 'lease', state: 'background' }]);

    client.setLease('active');
    expect(leaseFrames(ws)).toEqual([
      { type: 'lease', state: 'background' },
      { type: 'lease', state: 'active' },
    ]);

    client.close();
  });

  it('sends nothing for a client that never leases, on any connection', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    try {
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      client.subscribe('thread:updated', () => {});
      await vi.advanceTimersByTimeAsync(0);
      const first = MockWebSocket.instances[0]!;
      first.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      // `active` is the resting state AND the never-set one, so even
      // stating it explicitly here would be a change; stating nothing is
      // what every desktop and browser client does.
      expect(leaseFrames(first)).toHaveLength(0);

      first.triggerClose();
      await vi.advanceTimersByTimeAsync(125);
      const second = MockWebSocket.instances[1]!;
      second.acceptOpen();
      await flushMicrotasks();
      expect(leaseFrames(second)).toHaveLength(0);

      client.close();
    } finally {
      vi.useRealTimers();
      vi.restoreAllMocks();
    }
  });

  it('retains a lease set while disconnected and states it on open', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });

    // No socket yet — the send is dropped, the state is kept.
    client.setLease('background');

    client.subscribe('thread:updated', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();

    expect(leaseFrames(ws)).toEqual([{ type: 'lease', state: 'background' }]);

    client.close();
  });

  it('restates a background lease after a reconnect, and stops once resumed', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    try {
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      client.subscribe('thread:updated', () => {});
      await vi.advanceTimersByTimeAsync(0);
      const first = MockWebSocket.instances[0]!;
      first.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      client.setLease('background');

      first.triggerClose();
      await vi.advanceTimersByTimeAsync(125);
      const second = MockWebSocket.instances[1]!;
      second.acceptOpen();
      await flushMicrotasks();

      // A fresh connection starts ACTIVE on the backend, so a phone that
      // slept through the drop would otherwise be streamed at full rate.
      // Beside the watch restatement and ahead of the replay it precedes.
      expect(leaseFrames(second)).toEqual([{ type: 'lease', state: 'background' }]);
      expect(second.sent.at(-1)).toMatchObject({ type: 'replay' });

      client.setLease('active');
      second.triggerClose();
      // Second reconnect of this client: the backoff ladder has climbed, so
      // the wait is longer than the first one's.
      await vi.advanceTimersByTimeAsync(2000);
      const third = MockWebSocket.instances[2]!;
      third.acceptOpen();
      await flushMicrotasks();
      // Nothing to restate: the new connection already is what we want.
      expect(leaseFrames(third)).toHaveLength(0);

      client.close();
    } finally {
      vi.useRealTimers();
      vi.restoreAllMocks();
    }
  });
});

// The client half of the screen-presence frame
// (internal/transport/presence.go).
//
// It states whether this screen is being LOOKED AT, which the backend reads
// for one decision — whether to raise an OS notification — and for nothing
// about delivery. So the coverage here is about the frame's own contract:
//
//   - both halves replace the last frame together, and an identical state
//     writes no bytes
//   - a client that never composes one puts NO presence byte on the wire
//   - a composed presence is RESTATED after every reconnect, including an
//     unattended one: the backend treats an unstated presence as
//     unattended, so there is no resting value a new connection holds
describe('presence frame', () => {
  beforeEach(() => {
    MockWebSocket.reset();
    sessionStorage.clear();
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  function presenceFrames(ws: MockWebSocket): Array<Record<string, unknown>> {
    return ws.sent.filter((frame) => frame.type === 'presence');
  }

  async function connectedClient() {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('thread:updated', () => {});
    await flushMicrotasks();
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    return { client, ws };
  }

  it('states a presence once, dedups a repeat, and replaces both halves', async () => {
    const { client, ws } = await connectedClient();

    client.setPresence(true, ['t-b', 't-a']);
    // Same state, different order: the set is sorted before the compare, so
    // a pane reorder that changes nothing writes nothing.
    client.setPresence(true, ['t-a', 't-b']);
    expect(presenceFrames(ws)).toEqual([
      { type: 'presence', focused: true, active: false, threads: ['t-a', 't-b'] },
    ]);

    // Blurred AND the panes gone, in one frame. Not a latch.
    client.setPresence(false, []);
    expect(presenceFrames(ws).at(-1)).toEqual({ type: 'presence', focused: false, active: false, threads: [] });

    // Either half alone is a change.
    client.setPresence(true, []);
    expect(presenceFrames(ws).at(-1)).toEqual({ type: 'presence', focused: true, active: false, threads: [] });

    client.close();
  });

  it('sends nothing for a client that never composes one', async () => {
    const { client, ws } = await connectedClient();
    expect(presenceFrames(ws)).toHaveLength(0);
    client.close();
  });

  it('refuses a set past the wire bound and leaves the last one standing', async () => {
    const { client, ws } = await connectedClient();
    client.setPresence(true, ['t-a']);

    const tooMany = Array.from({ length: MAX_WATCH_THREADS + 1 }, (_, i) => `t${i}`);
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    client.setPresence(true, tooMany);
    expect(warn).toHaveBeenCalled();
    // A truncated set would claim a thread is off screen when it is not.
    expect(presenceFrames(ws)).toEqual([
      { type: 'presence', focused: true, active: false, threads: ['t-a'] },
    ]);

    client.close();
  });

  it('restates the presence after a reconnect, unattended states included', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    try {
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      client.subscribe('thread:updated', () => {});
      await vi.advanceTimersByTimeAsync(0);
      const first = MockWebSocket.instances[0]!;
      first.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      client.setPresence(true, ['t-a']);

      first.triggerClose();
      await vi.advanceTimersByTimeAsync(125);
      const second = MockWebSocket.instances[1]!;
      second.acceptOpen();
      await flushMicrotasks();
      // Beside the watch and lease restatements, ahead of the replay.
      expect(presenceFrames(second)).toEqual([
        { type: 'presence', focused: true, active: false, threads: ['t-a'] },
      ]);
      expect(second.sent.at(-1)).toMatchObject({ type: 'replay' });

      // And an UNATTENDED state is restated too, unlike the lease's
      // `active`: there is no resting presence the backend already holds,
      // and a screen that reconnected without restating would go back to
      // being treated as unattended anyway. Restating it is what keeps the
      // wire state and this client's idea of it the same object.
      client.setPresence(false, []);
      second.triggerClose();
      await vi.advanceTimersByTimeAsync(2000);
      const third = MockWebSocket.instances[2]!;
      third.acceptOpen();
      await flushMicrotasks();
      expect(presenceFrames(third)).toEqual([
        { type: 'presence', focused: false, active: false, threads: [] },
      ]);

      client.close();
    } finally {
      vi.useRealTimers();
      vi.restoreAllMocks();
    }
  });
});

// A shell page's manifest can only describe a socket at the origin that
// served the document, which is the one origin a shell page knows is
// wrong. So the dial carries it onto the endpoint, and an ATTACHED
// backend's absolute wsUrl — a phone holds one client per machine, each
// remote — is left exactly as it came.
describe('WSClient under a shell origin', () => {
  const ENDPOINT = 'https://desk.tail-scale.ts.net:7777';

  beforeEach(() => {
    MockWebSocket.reset();
    sessionStorage.clear();
    setHomeEndpoint(ENDPOINT);
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('dials the endpoint for a manifest that names a relative socket', async () => {
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: '/ws' }),
    });
    client.callByName('Anything', []).catch(() => {});
    await flushMicrotasks();

    const dialed = new URL(MockWebSocket.instances[0]!.url);
    expect(dialed.protocol).toBe('wss:');
    expect(dialed.host).toBe('desk.tail-scale.ts.net:7777');
    expect(dialed.pathname).toBe('/ws');
    client.close();
  });

  it('leaves the absolute socket of an attached machine alone', async () => {
    const client = createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'wss://laptop.tail-scale.ts.net:7777/ws' }),
    });
    client.callByName('Anything', []).catch(() => {});
    await flushMicrotasks();

    expect(new URL(MockWebSocket.instances[0]!.url).host)
      .toBe('laptop.tail-scale.ts.net:7777');
    client.close();
  });
});

// Watermark frames (internal/transport Event.Watermark): a cursor-only
// event the server sends for frames it withheld from this connection, so
// the cursor a reconnect sends stays near the head of a channel the client
// receives only part of.
describe('watermark frames', () => {
  const ITEMS = 'provider:item_event';
  const SEEDS = 'highlight:live';

  beforeEach(() => {
    MockWebSocket.reset();
    sessionStorage.clear();
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  async function open() {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const seen: Array<{ channel: string; data: unknown }> = [];
    const gaps: unknown[] = [];
    const diagnostics = vi.fn();
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    client.setDiagnosticsSink(diagnostics);
    client.subscribe(transportGapChannel, (data) => gaps.push(data));
    for (const channel of [ITEMS, SEEDS]) client.subscribe(channel, (data) => seen.push({ channel, data }));
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances[0]!;
    ws.acceptOpen();
    await flushMicrotasks();
    return { client, ws, seen, gaps, diagnostics, warn };
  }

  // Drops ws and returns the next socket with the cursors its replay frame asked from.
  async function reconnect(ws: MockWebSocket) {
    const count = MockWebSocket.instances.length;
    ws.triggerClose();
    await vi.advanceTimersByTimeAsync(125);
    const next = MockWebSocket.instances[count]!;
    next.acceptOpen();
    await flushMicrotasks();
    const replay = next.sent.find((frame) => frame.type === 'replay')!;
    return { next, cursors: replay.lastSeqByChannel as Record<string, number> };
  }

  it('advances the cursor forward only and dispatches nothing', async () => {
    const { client, ws, seen, gaps, diagnostics, warn } = await open();
    ws.pushFrame({ type: 'event', channel: ITEMS, seq: 3, data: 'a' });
    ws.pushFrame({ type: 'event', channel: ITEMS, seq: 9, watermark: true });
    // Below the cursor, as when a frame moved it first: left alone.
    ws.pushFrame({ type: 'batch', events: [{ channel: ITEMS, seq: 6, watermark: true }] });
    // A channel with no cursor yet takes the watermark's seq.
    ws.pushFrame({ type: 'batch', events: [{ channel: SEEDS, seq: 4, watermark: true }] });

    expect(seen).toEqual([{ channel: ITEMS, data: 'a' }]);
    expect(gaps).toEqual([]);
    expect(diagnostics).not.toHaveBeenCalled();
    expect(warn).not.toHaveBeenCalled();
    const { cursors } = await reconnect(ws);
    expect(cursors).toMatchObject({ [ITEMS]: 9, [SEEDS]: 4 });
    client.close();
  });

  // No watch set is armed, so the forward-skip heuristic is live on every
  // channel: only the cursor the watermark moved keeps the next frame
  // contiguous.
  it('keeps the next live frame after a watermark from reading as a drop', async () => {
    const { client, ws, seen, gaps } = await open();
    ws.pushFrame({ type: 'event', channel: SEEDS, seq: 3, data: 's3' });
    ws.pushFrame({ type: 'event', channel: SEEDS, seq: 9, watermark: true });
    ws.pushFrame({ type: 'event', channel: SEEDS, seq: 10, data: 's10' });

    expect(gaps).toEqual([]);
    expect(seen.map((event) => event.data)).toEqual(['s3', 's10']);
    client.close();
  });

  it('waits in the replay buffer and applies in seq order', async () => {
    const { client, ws, seen, gaps } = await open();
    ws.pushFrame({ type: 'event', channel: ITEMS, seq: 10, data: 'e10' });
    const { next } = await reconnect(ws);
    // The live pump's watermark can reach the new socket ahead of the
    // replay answer carrying the frames below it.
    next.pushFrame({ type: 'event', channel: ITEMS, seq: 20, watermark: true });
    next.pushFrame({ type: 'batch', events: [
      { channel: ITEMS, seq: 11, data: 'e11' },
      { channel: ITEMS, seq: 12, data: 'e12' },
    ] });
    expect(seen.map((event) => event.data)).toEqual(['e10']);
    next.pushFrame({ type: 'replay' });

    expect(seen.map((event) => event.data)).toEqual(['e10', 'e11', 'e12']);
    expect(gaps).toEqual([]);
    const { cursors } = await reconnect(next);
    expect(cursors[ITEMS]).toBe(20);
    client.close();
  });

  it('accepts a watermark without data and rejects one without seq', async () => {
    const { client, ws } = await open();
    ws.pushFrame({ type: 'event', channel: ITEMS, watermark: true });
    ws.pushFrame({ type: 'batch', events: [
      { channel: SEEDS, watermark: true },
      { channel: ITEMS, seq: 7, watermark: true },
    ] });

    expect(client.getUnknownInputStats().kinds).toEqual({ 'event-shape': 2 });
    const { cursors } = await reconnect(ws);
    expect(cursors[ITEMS]).toBe(7);
    expect(cursors[SEEDS]).toBeUndefined();
    client.close();
  });
});

// Every way an outstanding RPC leaves the pending table: by its own answer,
// by a local refusal before or during the send, by its timeout, by a socket
// or client close, and, for a call parked across a transient close, by the
// re-send, a terminal latch, or a failed redial. Each exit settles the call
// exactly once and disarms its timeout timer.
describe('pending RPC settlement', () => {
  const RETRY_METHOD = 42;
  // SavePRCIJobLog: its budget makes a timeout delay no other client timer
  // shares, so the RPC's own timer can be told apart.
  const TIMED_METHOD = 1537914193;

  beforeEach(() => {
    MockWebSocket.reset();
    sessionStorage.clear();
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
  });

  // Mocks first: the timer spies wrap the fake timers and must come off
  // before the real ones go back.
  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  function retryClient(opts: Partial<Parameters<typeof createWSClient>[0]> = {}) {
    return createWSClient({
      WebSocketCtor: FakeCtor,
      bootstrap,
      retryOnTransientClose: [{ methodId: RETRY_METHOD, why: 'test seam' }],
      ...opts,
    });
  }

  async function openLatest(): Promise<MockWebSocket> {
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances.at(-1)!;
    ws.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    return ws;
  }

  function rpcFrames(ws: MockWebSocket): Array<Record<string, unknown>> {
    return ws.sent.filter((f) => f.type === 'rpc');
  }

  // Settlement observed without awaiting, so a call that never settles
  // fails the assertion instead of hanging the test.
  function track(p: Promise<unknown>): { settled: boolean; value?: unknown; error?: unknown } {
    const state: { settled: boolean; value?: unknown; error?: unknown } = { settled: false };
    p.then(
      (value) => Object.assign(state, { settled: true, value }),
      (error: unknown) => Object.assign(state, { settled: true, error }),
    );
    return state;
  }

  // An allowlisted call admitted on the first socket and parked by a
  // transient close. The ladder's next attempt is queued, not dialed.
  async function parkedCall(client: ReturnType<typeof createWSClient>) {
    const call = track(client.callByID(RETRY_METHOD, ['arg']));
    const first = await openLatest();
    const id = rpcFrames(first)[0]!.id as string;
    first.triggerClose(1006);
    await vi.advanceTimersByTimeAsync(0);
    expect(call.settled).toBe(false);
    return { call, id };
  }

  // The RPC timeout timer armed for TIMED_METHOD and whether that exact
  // timer has since been cleared.
  function watchRpcTimer(): { cleared: () => boolean } {
    const setSpy = vi.spyOn(globalThis, 'setTimeout');
    const clearSpy = vi.spyOn(globalThis, 'clearTimeout');
    return {
      cleared: () => {
        const armed = setSpy.mock.calls.flatMap((args, i) =>
          args[1] === rpcWaitMs(TIMED_METHOD) ? [setSpy.mock.results[i]!.value as unknown] : []);
        expect(armed).toHaveLength(1);
        return clearSpy.mock.calls.some((args) => args[0] === armed[0]);
      },
    };
  }

  it('rejects an unserializable call with bad_params without waiting for its timeout', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const call = track(client.callByID(1, [1n]));
    const ws = await openLatest();

    expect(call.settled).toBe(true);
    expect(call.error).toBeInstanceOf(TransportError);
    expect((call.error as TransportError).code).toBe('bad_params');
    expect(rpcFrames(ws)).toHaveLength(0);
    client.close();
  });

  it('releases a parked call with the terminal refusal and leaves unparked calls to their own exit', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const fetchSpy = vi
      .fn<() => Promise<{ wsUrl: string; token: string; remote?: boolean }>>()
      .mockResolvedValueOnce({ wsUrl: 'ws://example/ws', token: 't', remote: true })
      .mockRejectedValue(new BootstrapRejectedError(404));
    // An attached backend, so the manual retry below refetches its
    // manifest, and the refusal latches.
    const client = retryClient({ bootstrap: fetchSpy, backend: 'remote-computer', loopbackOrigin: () => true });
    const { call: parked } = await parkedCall(client);

    client.triggerReconnect();
    const sibling = track(client.callByID(1, []));
    await vi.advanceTimersByTimeAsync(0);

    expect(client.getStatus().status).toBe('unauthorized');
    expect(parked.settled).toBe(true);
    expect(parked.error).toBeInstanceOf(DisconnectedError);
    expect((parked.error as DisconnectedError).terminal).toBe(true);
    expect((parked.error as DisconnectedError).diagnostic).toMatch(/refused this session credential/);
    // The sibling was awaiting the connect, not parked: the failed attempt
    // settles it, not the release.
    expect(sibling.settled).toBe(true);
    expect(sibling.error).not.toBe(parked.error);
    client.close();
  });

  it('close() rejects parked and unsent allowlisted calls as client closed', async () => {
    const client = retryClient();
    const { call: parked } = await parkedCall(client);
    // The queued attempt dials; this socket's close event stays pending,
    // as a browser's does, so close() itself settles the calls.
    await vi.advanceTimersByTimeAsync(300);
    const redial = MockWebSocket.instances.at(-1)!;
    redial.deferClose = true;
    const unsent = track(client.callByID(RETRY_METHOD, ['second']));
    await vi.advanceTimersByTimeAsync(0);

    client.close();
    await vi.advanceTimersByTimeAsync(0);

    for (const call of [parked, unsent]) {
      expect(call.settled).toBe(true);
      expect(call.error).toBeInstanceOf(DisconnectedError);
      expect((call.error as DisconnectedError).diagnostic).toBe('client closed');
      expect((call.error as DisconnectedError).terminal).toBe(true);
    }
  });

  it('a parked call that times out during the outage is not re-sent on the next open', async () => {
    const client = retryClient();
    const { call } = await parkedCall(client);
    await vi.advanceTimersByTimeAsync(300);
    const redial = MockWebSocket.instances.at(-1)!;

    await vi.advanceTimersByTimeAsync(rpcWaitMs(RETRY_METHOD));
    expect(call.settled).toBe(true);
    expect((call.error as TransportError).code).toBe('timeout');

    redial.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    expect(redial.sent[0]).toMatchObject({ type: 'replay' });
    expect(rpcFrames(redial)).toHaveLength(0);
    client.close();
  });

  it('stops flushRPCs immediately when send synchronously closes the socket, keeping remaining unsent calls queued for reconnect', async () => {
    const client = retryClient();
    const first = track(client.callByID(1, ['first']));
    const second = track(client.callByID(RETRY_METHOD, ['second']));
    const third = track(client.callByID(RETRY_METHOD, ['third']));
    await vi.advanceTimersByTimeAsync(0);

    const ws1 = MockWebSocket.instances.at(-1)!;
    const origSend = ws1.send.bind(ws1);
    let rpcSendCount = 0;
    ws1.send = (data: string) => {
      origSend(data);
      const parsed = JSON.parse(data) as { type?: string };
      if (parsed.type === 'rpc' && ++rpcSendCount === 1) {
        // Synchronously close the socket during send of frame 1. Without a
        // per-iteration readyState check, flushRPCs pops frames 2 and 3 into
        // onWire after failPending parks/leaves them unsent and silently drops
        // them in sendFrame().
        ws1.triggerClose(1006);
      }
    };

    ws1.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    // Frame 1 was on the wire when ws1 dropped (non-allowlisted -> rejected).
    expect(first.settled).toBe(true);
    expect(first.error).toBeInstanceOf(DisconnectedError);
    // Frames 2 and 3 were never sent on ws1 and must remain unsent (not stranded).
    expect(rpcFrames(ws1)).toHaveLength(1);
    expect(second.settled).toBe(false);
    expect(third.settled).toBe(false);

    // Reconnect: frames 2 and 3 flush cleanly in order on the new socket.
    await vi.advanceTimersByTimeAsync(300);
    const ws2 = MockWebSocket.instances.at(-1)!;
    ws2.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);

    const resent = rpcFrames(ws2);
    expect(resent).toHaveLength(2);
    expect(resent.map((f) => f.params)).toEqual([['second'], ['third']]);
    for (const frame of resent) {
      const params = frame.params as unknown[];
      ws2.pushFrame({ type: 'rpc', id: frame.id, result: params[0] });
    }
    await vi.advanceTimersByTimeAsync(0);

    expect(second.settled).toBe(true);
    expect(second.value).toBe('second');
    expect(third.settled).toBe(true);
    expect(third.value).toBe('third');
    client.close();
  });

  // A terminal close of a live socket rejects an allowlisted call rather
  // than parking it: no open follows for its re-send. Revoking the paired
  // session latches pairing-required and force-closes the socket while
  // the client itself stays open.
  it('a terminal socket close rejects an in-flight allowlisted call instead of parking it', async () => {
    localStorage.clear();
    try {
      const grant = async () =>
        new Response(
          JSON.stringify({
            sessionId: 'sess-1',
            credential: 'cred-1',
            // Inside the renewal margin one check interval after the dial.
            expiresAtMs: Date.now() + 85_000,
            refreshSecret: 'refresh-1',
            refreshExpiresAtMs: Date.now() + 3600_000,
          }),
          { status: 200 },
        );
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: 'http://example', token: 'link-token' },
        'Test browser',
        grant as unknown as typeof fetch,
      );
      vi.stubGlobal('fetch', vi.fn(async (path: string) =>
        path === '/auth/token'
          ? new Response(JSON.stringify({ reason: 'revoked_session' }), { status: 401 })
          : new Response(JSON.stringify({ ticket: 'tik-1' }), { status: 200 })));

      const client = retryClient();
      const call = track(client.callByID(RETRY_METHOD, ['arg']));
      const ws = await openLatest();
      expect(rpcFrames(ws)).toHaveLength(1);
      ws.pushFrame({ type: 'replay' });

      await vi.advanceTimersByTimeAsync(SESSION_RENEWAL_CHECK_INTERVAL_MS);
      await vi.waitFor(() => expect(client.getStatus().status).toBe('pairing-required'));
      expect(ws.readyState).toBe(3);
      expect(call.settled).toBe(true);
      expect(call.error).toBeInstanceOf(DisconnectedError);
      expect((call.error as DisconnectedError).terminal).toBe(true);
      client.close();
    } finally {
      clearPairedSession();
      vi.unstubAllGlobals();
    }
  });

  // A parked call is settled by the next live close even when the redial
  // dies before it opens, so its one re-send is never made.
  it('a failed redial rejects a parked call with that close', async () => {
    const client = retryClient();
    const { call } = await parkedCall(client);
    await vi.advanceTimersByTimeAsync(300);
    MockWebSocket.instances.at(-1)!.triggerClose(1006, 'redial died');
    await vi.advanceTimersByTimeAsync(0);

    expect(call.settled).toBe(true);
    expect(call.error).toMatchObject({ closeReason: 'redial died' });
    client.close();
  });

  describe('disarms the RPC timeout timer on every exit', () => {
    it('reply', async () => {
      const timer = watchRpcTimer();
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      const call = track(client.callByID(TIMED_METHOD, []));
      const ws = await openLatest();
      ws.pushFrame({ type: 'rpc', id: rpcFrames(ws)[0]!.id, result: 'ok' });
      await vi.advanceTimersByTimeAsync(0);
      expect(call.value).toBe('ok');
      expect(timer.cleared()).toBe(true);
      client.close();
    });

    it('error reply', async () => {
      const timer = watchRpcTimer();
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      const call = track(client.callByID(TIMED_METHOD, []));
      const ws = await openLatest();
      ws.pushFrame({ type: 'rpc', id: rpcFrames(ws)[0]!.id, error: { code: 'bad_params', message: 'no' } });
      await vi.advanceTimersByTimeAsync(0);
      expect((call.error as TransportError).code).toBe('bad_params');
      expect(timer.cleared()).toBe(true);
      client.close();
    });

    it('inbound oversized frame', async () => {
      vi.spyOn(console, 'error').mockImplementation(() => {});
      const timer = watchRpcTimer();
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap, maxFrameBytes: 4096 });
      const call = track(client.callByID(TIMED_METHOD, []));
      const ws = await openLatest();
      ws.pushRawText(`{"type":"rpc","id":"${rpcFrames(ws)[0]!.id as string}","result":"${'x'.repeat(4097)}"}`);
      await vi.advanceTimersByTimeAsync(0);
      expect((call.error as TransportError).code).toBe('frame_too_large');
      expect(timer.cleared()).toBe(true);
      client.close();
    });

    it('oversized outbound frame', async () => {
      const timer = watchRpcTimer();
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap, maxOutboundFrameBytes: 4096 });
      const call = track(client.callByID(TIMED_METHOD, ['x'.repeat(4097)]));
      await openLatest();
      expect((call.error as TransportError).code).toBe('frame_too_large');
      expect(timer.cleared()).toBe(true);
      client.close();
    });

    it('send throw', async () => {
      vi.spyOn(console, 'warn').mockImplementation(() => {});
      const timer = watchRpcTimer();
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      void client.subscribe('x', () => {});
      const ws = await openLatest();
      ws.sendError = new Error('send broken');
      const call = track(client.callByID(TIMED_METHOD, []));
      await vi.advanceTimersByTimeAsync(0);
      expect((call.error as DisconnectedError).diagnostic).toMatch(/send failed/);
      expect(timer.cleared()).toBe(true);
      client.close();
    });

    it('serialize failure', async () => {
      vi.spyOn(console, 'warn').mockImplementation(() => {});
      const timer = watchRpcTimer();
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      const call = track(client.callByID(TIMED_METHOD, [1n]));
      await openLatest();
      expect((call.error as TransportError).code).toBe('bad_params');
      expect(timer.cleared()).toBe(true);
      client.close();
    });

    it('connect rejection', async () => {
      vi.spyOn(console, 'warn').mockImplementation(() => {});
      localStorage.clear();
      const timer = watchRpcTimer();
      const client = createWSClient({
        WebSocketCtor: FakeCtor,
        bootstrap: async () => ({ wsUrl: 'ws://example/ws', token: 't', remote: true }),
        loopbackOrigin: () => false,
      });
      client.subscribe('x', () => {});
      await vi.advanceTimersByTimeAsync(0);
      expect(client.getStatus().status).toBe('pairing-required');
      const call = track(client.callByID(TIMED_METHOD, []));
      await vi.advanceTimersByTimeAsync(0);
      expect(call.error).toBeInstanceOf(DisconnectedError);
      expect(timer.cleared()).toBe(true);
      client.close();
    });

    it('socket close', async () => {
      const timer = watchRpcTimer();
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      const call = track(client.callByID(TIMED_METHOD, []));
      const ws = await openLatest();
      ws.triggerClose(1006);
      await vi.advanceTimersByTimeAsync(0);
      expect(call.error).toBeInstanceOf(DisconnectedError);
      expect(timer.cleared()).toBe(true);
      client.close();
    });

    it('client close', async () => {
      const timer = watchRpcTimer();
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      const call = track(client.callByID(TIMED_METHOD, []));
      const ws = await openLatest();
      ws.deferClose = true;
      client.close();
      await vi.advanceTimersByTimeAsync(0);
      expect((call.error as DisconnectedError).diagnostic).toBe('client closed');
      expect(timer.cleared()).toBe(true);
    });
  });

  it('a settled call frees its slot for the next admission', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const calls: Promise<unknown>[] = [];
    for (let i = 0; i < MAX_PENDING_RPCS; i++) {
      calls.push(client.callByID(1, []).catch(() => {}));
    }
    const ws = await openLatest();
    await expect(client.callByID(1, [])).rejects.toMatchObject({ code: 'client_overloaded' });

    ws.pushFrame({ type: 'rpc', id: rpcFrames(ws)[0]!.id, result: 'ok' });
    const admitted = track(client.callByID(2, []));
    await vi.advanceTimersByTimeAsync(0);
    expect(admitted.settled).toBe(false);
    // The freed wire slot goes to the oldest queued call, not the newcomer.
    expect(rpcFrames(ws)).toHaveLength(MAX_WIRE_RPCS + 1);
    expect(rpcFrames(ws).at(-1)).toMatchObject({ methodId: 1 });

    client.close();
    await Promise.allSettled(calls);
  });

  describe('wire pacing', () => {
    // Fills every wire slot of the socket `openLatest` opens next.
    function fillWire(client: ReturnType<typeof createWSClient>, methodId = 1): Array<ReturnType<typeof track>> {
      return Array.from({ length: MAX_WIRE_RPCS }, (_, i) => track(client.callByID(methodId, [`filler-${i}`])));
    }

    function answer(ws: MockWebSocket, frame: Record<string, unknown>): void {
      ws.pushFrame({ type: 'rpc', id: frame.id, result: frame.params });
    }

    it('keeps at most MAX_WIRE_RPCS calls unanswered on the socket and drains the rest in order', async () => {
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      const total = 100;
      const calls = Array.from({ length: total }, (_, i) => track(client.callByID(1, [i])));
      const ws = await openLatest();
      expect(rpcFrames(ws)).toHaveLength(MAX_WIRE_RPCS);

      for (let answered = 0; answered < total; answered++) {
        answer(ws, rpcFrames(ws)[answered]!);
        expect(rpcFrames(ws).length - (answered + 1)).toBe(Math.min(MAX_WIRE_RPCS, total - answered - 1));
      }
      await vi.advanceTimersByTimeAsync(0);
      const order = Array.from({ length: total }, (_, i) => i);
      expect(rpcFrames(ws).map((f) => (f.params as number[])[0])).toEqual(order);
      expect(calls.map((c) => c.value)).toEqual(order.map((i) => [i]));
      client.close();
    });

    it('times a queued call out as never sent and gives the freed slot to the call behind it', async () => {
      // The fillers and the call behind outlive the queued call's budget.
      expect(rpcWaitMs(TIMED_METHOD)).toBeGreaterThan(rpcWaitMs(1));
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      fillWire(client, TIMED_METHOD);
      const queued = track(client.callByID(1, ['queued']));
      const behind = track(client.callByID(TIMED_METHOD, ['behind']));
      const ws = await openLatest();
      // Completes replay, so its deadline does not retire the socket.
      ws.pushFrame({ type: 'replay' });

      for (let left = rpcWaitMs(1); left > 0;) {
        const step = Math.min(left, 15_000);
        await vi.advanceTimersByTimeAsync(step);
        left -= step;
        if (ws.readyState === 1) ws.pushFrame({ type: 'ping' });
      }
      expect(queued.error).toBeInstanceOf(TransportError);
      expect((queued.error as TransportError).code).toBe('timeout');
      expect((queued.error as Error).message).toMatch(/before it was sent$/);
      expect(rpcFrames(ws)).toHaveLength(MAX_WIRE_RPCS);

      answer(ws, rpcFrames(ws)[0]!);
      expect(rpcFrames(ws)).toHaveLength(MAX_WIRE_RPCS + 1);
      expect(rpcFrames(ws).at(-1)).toMatchObject({ params: ['behind'] });
      expect(rpcFrames(ws).some((f) => (f.params as unknown[])[0] === 'queued')).toBe(false);
      expect(behind.settled).toBe(false);
      client.close();
    });

    it('writes no queued call whose deadline passed while calls ahead of it timed out', async () => {
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      const calls = Array.from({ length: 2 * MAX_WIRE_RPCS }, (_, i) => track(client.callByID(1, [i])));
      const ws = await openLatest();
      ws.pushFrame({ type: 'replay' });
      expect(rpcFrames(ws)).toHaveLength(MAX_WIRE_RPCS);

      // Every call shares one deadline: each written call's timeout frees a
      // slot just before the queued calls' own timers fire.
      for (let left = rpcWaitMs(1); left > 0;) {
        const step = Math.min(left, 15_000);
        await vi.advanceTimersByTimeAsync(step);
        left -= step;
        if (ws.readyState === 1) ws.pushFrame({ type: 'ping' });
      }
      expect(rpcFrames(ws)).toHaveLength(MAX_WIRE_RPCS);
      for (const call of calls.slice(MAX_WIRE_RPCS)) {
        expect((call.error as TransportError).code).toBe('timeout');
        expect((call.error as Error).message).toMatch(/before it was sent$/);
      }
      client.close();
    });

    it('a transient close rejects a queued call and writes a queued allowlisted call once after replay', async () => {
      const client = retryClient();
      const fillers = fillWire(client);
      const plain = track(client.callByID(1, ['plain']));
      const retried = track(client.callByID(RETRY_METHOD, ['retried']));
      const first = await openLatest();
      expect(rpcFrames(first)).toHaveLength(MAX_WIRE_RPCS);

      first.triggerClose(1006);
      await vi.advanceTimersByTimeAsync(0);
      for (const call of [...fillers, plain]) {
        expect(call.error).toBeInstanceOf(DisconnectedError);
        expect((call.error as DisconnectedError).terminal).toBe(false);
      }
      expect(retried.settled).toBe(false);

      await vi.advanceTimersByTimeAsync(300);
      const redial = await openLatest();
      expect(redial.sent.findIndex((f) => f.type === 'replay'))
        .toBeLessThan(redial.sent.findIndex((f) => f.type === 'rpc'));
      expect(rpcFrames(redial)).toEqual([expect.objectContaining({ methodId: RETRY_METHOD, params: ['retried'] })]);
      answer(redial, rpcFrames(redial)[0]!);
      await vi.advanceTimersByTimeAsync(0);
      expect(retried.value).toEqual(['retried']);
      client.close();
    });

    it('a queued allowlisted call keeps its re-send across a close before its first write', async () => {
      const client = retryClient();
      fillWire(client);
      const call = track(client.callByID(RETRY_METHOD, ['retried']));
      const first = await openLatest();
      first.triggerClose(1006);
      await vi.advanceTimersByTimeAsync(300);
      const second = await openLatest();
      expect(rpcFrames(second)).toEqual([expect.objectContaining({ params: ['retried'] })]);

      // Its first write was on `second`; this close spends the one re-send.
      second.triggerClose(1006);
      await vi.advanceTimersByTimeAsync(0);
      expect(call.settled).toBe(false);
      await vi.advanceTimersByTimeAsync(300);
      const third = await openLatest();
      expect(rpcFrames(third)).toEqual([expect.objectContaining({ params: ['retried'] })]);

      third.triggerClose(1006);
      await vi.advanceTimersByTimeAsync(0);
      expect(call.error).toBeInstanceOf(DisconnectedError);
      client.close();
    });

    it('a terminal latch rejects a queued allowlisted call with the refusal', async () => {
      vi.spyOn(console, 'warn').mockImplementation(() => {});
      const fetchSpy = vi
        .fn<() => Promise<{ wsUrl: string; token: string; remote?: boolean }>>()
        .mockResolvedValueOnce({ wsUrl: 'ws://example/ws', token: 't', remote: true })
        .mockRejectedValue(new BootstrapRejectedError(404));
      const client = retryClient({ bootstrap: fetchSpy, backend: 'remote-computer', loopbackOrigin: () => true });
      fillWire(client);
      const queued = track(client.callByID(RETRY_METHOD, ['queued']));
      const first = await openLatest();
      first.triggerClose(1006);
      await vi.advanceTimersByTimeAsync(0);
      expect(queued.settled).toBe(false);

      client.triggerReconnect();
      await vi.advanceTimersByTimeAsync(0);
      expect(client.getStatus().status).toBe('unauthorized');
      expect(queued.error).toBeInstanceOf(DisconnectedError);
      expect((queued.error as DisconnectedError).terminal).toBe(true);
      expect((queued.error as DisconnectedError).diagnostic).toMatch(/refused this session credential/);
      client.close();
    });

    it('close() rejects written and queued calls and writes nothing more', async () => {
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      const fillers = fillWire(client);
      const queued = track(client.callByID(1, ['queued']));
      const ws = await openLatest();
      ws.deferClose = true;

      client.close();
      await vi.advanceTimersByTimeAsync(0);
      for (const call of [...fillers, queued]) {
        expect((call.error as DisconnectedError).diagnostic).toBe('client closed');
      }
      expect(rpcFrames(ws)).toHaveLength(MAX_WIRE_RPCS);
    });

    // session-ended forces a reconnect while the socket still reads OPEN.
    // Settling the written calls must not write queued ones to it.
    it('writes no queued call to a socket a session-ended frame retires', async () => {
      vi.spyOn(console, 'warn').mockImplementation(() => {});
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      fillWire(client);
      const queued = Array.from({ length: 5 }, (_, i) => track(client.callByID(1, [`queued-${i}`])));
      const ws = await openLatest();
      ws.deferClose = true;

      ws.pushFrame({ type: 'session-ended', error: { code: 'auth_failed', reason: 'revoked_session' } });
      await vi.advanceTimersByTimeAsync(0);
      expect(rpcFrames(ws)).toHaveLength(MAX_WIRE_RPCS);
      for (const call of queued) expect(call.error).toBeInstanceOf(DisconnectedError);
      client.close();
    });

    it('a run of unserializable queued calls fails each and writes the call behind them', async () => {
      vi.spyOn(console, 'warn').mockImplementation(() => {});
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      fillWire(client);
      const bad = Array.from({ length: MAX_PENDING_RPCS - MAX_WIRE_RPCS - 1 }, () => track(client.callByID(1, [1n])));
      const good = track(client.callByID(1, ['good']));
      const ws = await openLatest();

      answer(ws, rpcFrames(ws)[0]!);
      await vi.advanceTimersByTimeAsync(0);
      expect(bad.every((call) => (call.error as TransportError | undefined)?.code === 'bad_params')).toBe(true);
      expect(rpcFrames(ws).at(-1)).toMatchObject({ params: ['good'] });
      expect(good.settled).toBe(false);
      client.close();
    });

    it('a step-up retry waits for a wire slot and carries its token when written', async () => {
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      client.installStepUpProver({
        wants: (err) => err instanceof TransportError && err.code === 'step_up_required',
        prove: async () => 'proof-1',
      });
      const gated = track(client.callByID(7, ['gated']));
      const fillers = Array.from({ length: MAX_WIRE_RPCS }, (_, i) => track(client.callByID(1, [`filler-${i}`])));
      const ws = await openLatest();
      expect(rpcFrames(ws)).toHaveLength(MAX_WIRE_RPCS);

      // The refusal frees the gated call's slot for the oldest queued
      // filler, so the retry finds the wire full.
      ws.pushFrame({ type: 'rpc', id: rpcFrames(ws)[0]!.id, error: { code: 'step_up_required', message: 'prove it' } });
      await vi.advanceTimersByTimeAsync(0);
      expect(rpcFrames(ws)).toHaveLength(MAX_WIRE_RPCS + 1);
      expect(rpcFrames(ws).some((f) => f.stepUpToken !== undefined)).toBe(false);

      answer(ws, rpcFrames(ws)[1]!);
      const retry = rpcFrames(ws).at(-1)!;
      expect(retry).toMatchObject({ methodId: 7, params: ['gated'], stepUpToken: 'proof-1' });
      ws.pushFrame({ type: 'rpc', id: retry.id, result: 'proved' });
      await vi.advanceTimersByTimeAsync(0);
      expect(gated.value).toBe('proved');
      expect(fillers[0]!.value).toEqual(['filler-0']);
      client.close();
    });

    it('gives the socket redialAfterPairing opens a full set of wire slots', async () => {
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      fillWire(client);
      Array.from({ length: MAX_WIRE_RPCS + 2 }, (_, i) => track(client.callByID(1, [`queued-${i}`])));
      const first = await openLatest();
      expect(rpcFrames(first)).toHaveLength(MAX_WIRE_RPCS);

      void client.redialAfterPairing();
      const second = await openLatest();
      expect(second).not.toBe(first);
      expect(rpcFrames(second)).toHaveLength(MAX_WIRE_RPCS);
      expect(rpcFrames(second)[0]).toMatchObject({ params: ['queued-0'] });
      client.close();
    });
  });

  it('a call issued from a rejection handler during a socket close is admitted, not rejected by that close', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    let next: { settled: boolean; value?: unknown; error?: unknown } | null = null;
    const first = client.callByID(1, []).catch(() => {
      next = track(client.callByID(2, []));
    });
    const ws = await openLatest();
    ws.triggerClose(1006);
    await first;
    expect(next).not.toBeNull();
    expect(next!.settled).toBe(false);

    await vi.advanceTimersByTimeAsync(300);
    const redial = await openLatest();
    const frame = rpcFrames(redial).find((f) => f.methodId === 2)!;
    redial.pushFrame({ type: 'rpc', id: frame.id, result: 'rode-redial' });
    await vi.advanceTimersByTimeAsync(0);
    expect(next!.value).toBe('rode-redial');
    client.close();
  });

  it('a re-sent call is not sent again when redialAfterPairing replaces the socket', async () => {
    const client = retryClient();
    const { call, id } = await parkedCall(client);
    await vi.advanceTimersByTimeAsync(300);
    const resent = await openLatest();
    expect(resent.sent[0]).toMatchObject({ type: 'replay' });
    expect(rpcFrames(resent).map((f) => f.id)).toEqual([id]);

    void client.redialAfterPairing();
    const third = await openLatest();
    expect(third).not.toBe(resent);
    expect(rpcFrames(third)).toHaveLength(0);

    // The detach left the call outstanding; its answer still lands.
    third.pushFrame({ type: 'rpc', id, result: 'answered' });
    await vi.advanceTimersByTimeAsync(0);
    expect(call.value).toBe('answered');
    client.close();
  });
});

describe('client and socket lifetimes', () => {
  const PAGE_EVENTS = new Set(['visibilitychange', 'resume', 'online', 'pageshow']);

  beforeEach(() => {
    MockWebSocket.reset();
    sessionStorage.clear();
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  // Page-lifecycle listeners the client holds: added minus removed.
  function trackPageListeners(): () => number {
    const spies = [document, window].map((target) => ({
      add: vi.spyOn(target, 'addEventListener'),
      remove: vi.spyOn(target, 'removeEventListener'),
    }));
    const count = (calls: unknown[][]) => calls.filter(([type]) => PAGE_EVENTS.has(type as string)).length;
    return () => spies.reduce((sum, { add, remove }) => sum + count(add.mock.calls) - count(remove.mock.calls), 0);
  }

  function track(p: Promise<unknown>): { settled: boolean; value?: unknown; error?: unknown } {
    const state: { settled: boolean; value?: unknown; error?: unknown } = { settled: false };
    p.then(
      (value) => Object.assign(state, { settled: true, value }),
      (error: unknown) => Object.assign(state, { settled: true, error }),
    );
    return state;
  }

  function rpcId(ws: MockWebSocket, methodId: number): string {
    return ws.sent.find((f) => f.type === 'rpc' && f.methodId === methodId)!.id as string;
  }

  async function openLatest(): Promise<MockWebSocket> {
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances.at(-1)!;
    ws.acceptOpen();
    await vi.advanceTimersByTimeAsync(0);
    return ws;
  }

  function expectClientClosed(state: { settled: boolean; error?: unknown }): void {
    expect(state.settled).toBe(true);
    expect(state.error).toBeInstanceOf(DisconnectedError);
    expect((state.error as DisconnectedError).diagnostic).toBe('client closed');
    expect((state.error as DisconnectedError).terminal).toBe(true);
  }

  it('holds the page listeners until close() and releases them once', () => {
    const pageListeners = trackPageListeners();
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    expect(pageListeners()).toBe(4);
    client.close();
    client.close();
    expect(pageListeners()).toBe(0);
    expect(vi.getTimerCount()).toBe(0);
  });

  it('close() on an open socket settles everything as client closed before the socket closes', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const statuses: string[] = [];
    client.onStatusChange((snapshot) => statuses.push(snapshot.status));
    const call = track(client.callByID(1, []));
    // Synchronous close, as the native shell's socket delivers it.
    const ws = await openLatest();
    expect(ws.sent.some((f) => f.type === 'rpc')).toBe(true);
    statuses.length = 0;

    client.close();
    await vi.advanceTimersByTimeAsync(0);

    expectClientClosed(call);
    expect(ws.readyState).toBe(3);
    expect(ws.listenerCount()).toBe(0);
    expect(statuses).not.toContain('reconnecting');
    expect(vi.getTimerCount()).toBe(0);
    expect(client.isClosed()).toBe(true);
  });

  it('close() while the socket is connecting rejects the attempt as client closed', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const ready = track(client.ready());
    const call = track(client.callByID(1, []));
    await vi.advanceTimersByTimeAsync(0);
    const ws = MockWebSocket.instances[0]!;
    expect(ws.readyState).toBe(0);

    client.close();
    await vi.advanceTimersByTimeAsync(0);

    expectClientClosed(ready);
    expectClientClosed(call);
    expect(ws.listenerCount()).toBe(0);
    expect(vi.getTimerCount()).toBe(0);
  });

  it('close() during a queued backoff rejects whoever awaits it', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('foo', () => {});
    const first = await openLatest();
    first.triggerClose();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().status).toBe('reconnecting');
    const ready = track(client.ready());

    client.close();
    await vi.advanceTimersByTimeAsync(0);

    expectClientClosed(ready);
    expect(vi.getTimerCount()).toBe(0);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(MockWebSocket.instances).toHaveLength(1);
  });

  it('close() during a disarmed dormant backoff rejects whoever awaits it', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('foo', () => {});
    await vi.advanceTimersByTimeAsync(0);
    // Climb on sockets that never open until the ladder goes dormant.
    const started = Date.now();
    while (Date.now() - started <= DORMANT_AFTER_MS) {
      MockWebSocket.instances.at(-1)!.triggerClose();
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
    }
    MockWebSocket.instances.at(-1)!.triggerClose();
    await vi.advanceTimersByTimeAsync(0);
    expect(client.getStatus().dormant).toBe(true);
    client.setLease('background');
    expect(client.getStatus().nextAttemptAt).toBeNull();
    const ready = track(client.ready());

    client.close();
    await vi.advanceTimersByTimeAsync(0);

    expectClientClosed(ready);
    expect(vi.getTimerCount()).toBe(0);
  });

  it('close() mid-bootstrap constructs no socket and arms nothing', async () => {
    let release!: () => void;
    const stalled = () => new Promise<{ wsUrl: string; token: string }>((resolve) => {
      release = () => resolve({ wsUrl: 'ws://example/ws', token: 't' });
    });
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap: stalled });
    const ready = track(client.ready());
    await vi.advanceTimersByTimeAsync(0);

    client.close();
    release();
    await vi.advanceTimersByTimeAsync(0);

    expectClientClosed(ready);
    expect(MockWebSocket.instances).toHaveLength(0);
    expect(vi.getTimerCount()).toBe(0);
  });

  it('close() mid-redialAfterPairing resolves the redial and leaves no timer', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    track(client.ready());
    await openLatest();
    const redial = track(client.redialAfterPairing());
    await vi.advanceTimersByTimeAsync(0);
    // The unpaired socket was retired and the redial is waiting on a new one.
    expect(MockWebSocket.instances).toHaveLength(2);
    expect(redial.settled).toBe(false);

    client.close();
    await vi.advanceTimersByTimeAsync(0);

    expect(redial.settled).toBe(true);
    expect(redial.error).toBeUndefined();
    expect(vi.getTimerCount()).toBe(0);
  });

  // The peer began the close handshake and demand dialed a replacement
  // before the close event landed: that late close belongs to a socket
  // the client no longer has.
  it('a closing socket replaced before its close event lands reaches nothing', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    track(client.callByID(1, []));
    const first = await openLatest();
    first.deferClose = true;
    first.close();
    expect(first.readyState).toBe(2);
    const call = track(client.callByID(2, []));
    const second = await openLatest();
    expect(second).not.toBe(first);
    expect(first.listenerCount()).toBe(0);

    first.flushClose();
    await vi.advanceTimersByTimeAsync(0);

    expect(client.getStatus().status).toBe('connected');
    expect(call.settled).toBe(false);
    second.pushFrame({ type: 'rpc', id: rpcId(second, 2), result: 'ok' });
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
    expect(call.value).toBe('ok');
    expect(MockWebSocket.instances).toHaveLength(2);
    client.close();
  });

  it.each(['session ended', 'redial', 'client close'] as const)(
    'a socket retired by %s hears nothing afterwards',
    async (path) => {
      vi.spyOn(console, 'warn').mockImplementation(() => {});
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      const call = track(client.callByID(1, []));
      const ws = await openLatest();
      // A browser socket: the close event arrives after close() returns.
      ws.deferClose = true;
      const id = rpcId(ws, 1);
      if (path === 'session ended') ws.pushFrame({ type: 'session-ended', error: { code: 'auth_failed' } });
      else if (path === 'redial') void client.redialAfterPairing();
      else client.close();
      await vi.advanceTimersByTimeAsync(0);
      expect(ws.listenerCount()).toBe(0);
      const status = client.getStatus();
      const sockets = MockWebSocket.instances.length;

      ws.pushFrame({ type: 'rpc', id, result: 'late' });
      ws.triggerError();
      ws.flushClose();
      await vi.advanceTimersByTimeAsync(0);

      expect(client.getStatus()).toBe(status);
      expect(call.value).not.toBe('late');
      expect(MockWebSocket.instances).toHaveLength(sockets);
      client.close();
    },
  );

  // The renewal outlived its socket: whatever it learned is the next
  // dial's to act on, not a reason to latch or reconnect now.
  it('a renewal that ends after its socket retired does not act on the client', async () => {
    localStorage.clear();
    try {
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: 'http://example', token: 'link-token' },
        'Test browser',
        (async () => new Response(JSON.stringify({
          sessionId: 'sess-1',
          credential: 'cred-1',
          // Outside the renewal margin at the dial, inside it one check later.
          expiresAtMs: Date.now() + 85_000,
          refreshSecret: 'refresh-1',
          refreshExpiresAtMs: Date.now() + 3600_000,
        }), { status: 200 })) as unknown as typeof fetch,
      );
      let finishRenewal: ((response: Response) => void) | null = null;
      vi.stubGlobal('fetch', vi.fn(async (path: string) => {
        if (path === '/auth/token') return new Promise<Response>((resolve) => { finishRenewal = resolve; });
        return new Response(JSON.stringify({ ticket: 'tik-1' }), { status: 200 });
      }));
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      track(client.ready());
      await vi.waitFor(() => expect(MockWebSocket.instances).toHaveLength(1));
      const ws = await openLatest();
      ws.pushFrame({ type: 'replay' });
      await vi.advanceTimersByTimeAsync(SESSION_RENEWAL_CHECK_INTERVAL_MS);
      await vi.waitFor(() => expect(finishRenewal).not.toBeNull());

      ws.triggerClose();
      expect(client.getStatus().status).toBe('reconnecting');
      finishRenewal!(new Response(JSON.stringify({ reason: 'revoked_session' }), { status: 401 }));
      await vi.advanceTimersByTimeAsync(0);

      expect(client.getStatus().status).toBe('reconnecting');
      client.close();
    } finally {
      clearPairedSession();
      vi.unstubAllGlobals();
    }
  });

  it('a replay handler that closes the client stops the close path from reconnecting', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.onReplay((phase) => {
      if (phase === 'cancel') client.close();
    });
    const statuses: string[] = [];
    client.onStatusChange((snapshot) => statuses.push(snapshot.status));
    track(client.ready());
    const ws = await openLatest();
    statuses.length = 0;

    ws.triggerClose();
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);

    expect(client.isClosed()).toBe(true);
    expect(statuses).not.toContain('reconnecting');
    expect(vi.getTimerCount()).toBe(0);
    expect(MockWebSocket.instances).toHaveLength(1);
  });

  // The watchdog measures silence on the wall clock: a machine that slept
  // past the threshold wakes to a dead socket, and a monotonic clock that
  // paused with it would keep that socket for another full threshold.
  it('counts wall-clock time the timers did not see toward the stale verdict', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    track(client.ready());
    const ws = await openLatest();
    ws.pushFrame({ type: 'replay' });
    ws.pushFrame({ type: 'ping' });

    vi.setSystemTime(Date.now() + STALE_TRAFFIC_THRESHOLD_MS);
    await vi.advanceTimersByTimeAsync(STALE_CHECK_INTERVAL_MS);

    expect(ws.readyState).toBe(3);
    expect(client.getStatus().status).toBe('reconnecting');
    client.close();
  });

  // Retiring the closing socket during the replacement dial cancels its
  // replay, and that handler may close the client.
  it('a replay handler that closes the client while a closing socket is replaced dials nothing', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    track(client.ready());
    const first = await openLatest();
    client.onReplay((phase) => {
      if (phase === 'cancel') client.close();
    });
    first.deferClose = true;
    first.close();

    const ready = track(client.ready());
    await vi.advanceTimersByTimeAsync(0);

    expectClientClosed(ready);
    expect(client.isClosed()).toBe(true);
    expect(MockWebSocket.instances).toHaveLength(1);
    expect(first.listenerCount()).toBe(0);
    expect(vi.getTimerCount()).toBe(0);
  });

  // A renewal in flight holds its socket record past the socket's end; the
  // replay that socket was buffering must not stay reachable through it.
  it('releases a retired socket\'s replay buffer while a renewal is in flight', async () => {
    localStorage.clear();
    const push = ReplayBuffer.prototype.push;
    let bufferRef: WeakRef<ReplayBuffer> | null = null;
    ReplayBuffer.prototype.push = function (this: ReplayBuffer, ...args: Parameters<ReplayBuffer['push']>) {
      bufferRef ??= new WeakRef(this);
      return push.apply(this, args);
    };
    const renewal: { finish: ((response: Response) => void) | null } = { finish: null };
    try {
      await redeemPairing(
        { v: 1, backendId: 'b', endpoint: 'http://example', token: 'link-token' },
        'Test browser',
        (async () => new Response(JSON.stringify({
          sessionId: 'sess-1',
          credential: 'cred-1',
          expiresAtMs: Date.now() + 85_000,
          refreshSecret: 'refresh-1',
          refreshExpiresAtMs: Date.now() + 3600_000,
        }), { status: 200 })) as unknown as typeof fetch,
      );
      vi.stubGlobal('fetch', vi.fn(async (path: string) => {
        if (path === '/auth/token') return new Promise<Response>((resolve) => { renewal.finish = resolve; });
        return new Response(JSON.stringify({ ticket: 'tik-1' }), { status: 200 });
      }));
      const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
      track(client.ready());
      await vi.waitFor(() => expect(MockWebSocket.instances).toHaveLength(1));
      const ws = await openLatest();
      // Buffered behind the replay, which never completes.
      ws.pushFrame({ type: 'event', channel: 'notification:activated', seq: 1, data: { id: 'n' } });
      expect(bufferRef).not.toBeNull();
      // Inside the renewal margin; a resume checks the session at once.
      vi.setSystemTime(Date.now() + 30_000);
      window.dispatchEvent(new Event('online'));
      await vi.waitFor(() => expect(renewal.finish).not.toBeNull());

      client.close();
      await collectGarbage();

      expect(bufferRef!.deref()).toBeUndefined();
    } finally {
      ReplayBuffer.prototype.push = push;
      renewal.finish?.(new Response(JSON.stringify({ reason: 'temporarily_unavailable' }), { status: 503 }));
      clearPairedSession();
      vi.unstubAllGlobals();
    }
  });

  it('keeps one set of timers and listeners across reconnect cycles', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    client.subscribe('foo', () => {});
    const first = await openLatest();
    const timers = vi.getTimerCount();
    expect(timers).toBeGreaterThan(0);
    let previous = first;
    for (let cycle = 0; cycle < 3; cycle++) {
      previous.triggerClose();
      expect(previous.listenerCount()).toBe(0);
      await vi.advanceTimersByTimeAsync(RECONNECT_MAX_LOCAL_MS);
      const next = MockWebSocket.instances.at(-1)!;
      expect(next).not.toBe(previous);
      next.acceptOpen();
      await vi.advanceTimersByTimeAsync(0);
      expect(client.getStatus().status).toBe('connected');
      expect(vi.getTimerCount()).toBe(timers);
      expect(next.listenerCount()).toBe(4);
      previous = next;
    }
    client.close();
    expect(vi.getTimerCount()).toBe(0);
  });

  it('acquires no timer or listener per inbound frame', async () => {
    const client = createWSClient({ WebSocketCtor: FakeCtor, bootstrap });
    const seen: unknown[] = [];
    client.subscribe('thread:updated', (data) => seen.push(data));
    const ws = await openLatest();
    ws.pushFrame({ type: 'replay' });
    const timers = vi.getTimerCount();
    const listeners = ws.listenerCount();
    for (let seq = 1; seq <= 50; seq++) {
      ws.pushFrame({ type: 'event', channel: 'thread:updated', seq, data: seq });
      ws.pushFrame({ type: 'ping' });
    }
    expect(seen).toHaveLength(50);
    expect(vi.getTimerCount()).toBe(timers);
    expect(ws.listenerCount()).toBe(listeners);
    client.close();
  });
});

describe('transport contracts', () => {
  // The server refuses a call past its per-connection cap; the client's
  // wire cap must stay strictly below it (see MAX_WIRE_RPCS).
  it('keeps MAX_WIRE_RPCS below the server\'s DefaultMaxConcurrentRPCs', () => {
    expect(MAX_WIRE_RPCS).toBeGreaterThan(0);
    expect(MAX_WIRE_RPCS).toBeLessThan(SERVER_MAX_CONCURRENT_RPCS);
  });

  // emitGap owns restart-recovery bookkeeping; a second producer would emit
  // gaps that restart recovery cannot see and dispatch them twice.
  it('dispatches transport:gap from emitGap only', () => {
    expect(wsClientSource.match(/dispatchToSubscribers\(\s*(?:TRANSPORT_GAP_CHANNEL\b|['"]transport:gap['"])/g)).toHaveLength(1);
  });

  // A socket has listeners exactly while it is installed: connect()
  // installs it and retireSocket() removes it, and nothing else assigns.
  it('assigns the installed socket only in connect and retireSocket', () => {
    expect(wsClientSource.match(/this\.socket\s*=(?!=)/g)).toEqual(['this.socket =', 'this.socket =']);
  });
});
