import { afterEach, describe, expect, it, vi } from 'vitest';
import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { FakeCtor, flushMicrotasks, MockWebSocket } from '../../test/helpers/mockWebSocket';
import {
  BRIDGE_METHOD_IDS,
  BRIDGE_METHOD_NAMES,
  isBridgeMethod,
} from './methodRoutes';
import {
  __resetHarnessModeForTest,
  setHarnessPageProtocolVersionFromBootstrap,
  setHarnessSessionFromBootstrap,
} from './harnessMode';
import { classifyProtocol, normalizeProtocolVersion, protocolMismatchFromHello } from './protocol';
import { BEGIN_PASSKEY_STEP_UP_ID } from './stepUp';
import { createWSClient, isProtocolMismatchError } from './wsClient';

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  __resetHarnessModeForTest();
});

describe('protocol helpers & generated //ao:bridge allowlist', () => {
  it('normalizes absent/non-positive protocol versions to 1 and classifies both directions', () => {
    expect(normalizeProtocolVersion(undefined)).toBe(1);
    expect(normalizeProtocolVersion(0)).toBe(1);
    expect(normalizeProtocolVersion(-2)).toBe(1);
    expect(normalizeProtocolVersion(2)).toBe(2);

    expect(classifyProtocol(1, 0)).toBe('compatible');
    expect(classifyProtocol(2, 1)).toBe('peer-outdated');
    expect(classifyProtocol(1, 2)).toBe('self-outdated');
    expect(classifyProtocol(2, 2)).toBe('compatible');
  });

  it('allows generated //ao:bridge methods and rejects ordinary RPCs', () => {
    expect(BRIDGE_METHOD_NAMES.has('GetServiceUpdateStatus')).toBe(true);
    expect(BRIDGE_METHOD_NAMES.has('RequestServiceUpdate')).toBe(true);
    expect(BRIDGE_METHOD_NAMES.has('BeginPasskeyStepUp')).toBe(true);
    expect(BRIDGE_METHOD_IDS.has(BEGIN_PASSKEY_STEP_UP_ID)).toBe(true);
    expect(isBridgeMethod(BEGIN_PASSKEY_STEP_UP_ID)).toBe(true);
    expect(isBridgeMethod(undefined, 'GetServiceUpdateStatus')).toBe(true);
    expect(isBridgeMethod(undefined, 'GetSettings')).toBe(false);
    expect(isBridgeMethod(undefined, 'SendMessage')).toBe(false);
  });
});

describe('WSClient protocol gate', () => {
  it('holds all frames until hello, blocks pre-open non-bridge RPCs on peer-outdated, allows //ao:bridge, and gates inbound events', async () => {
    setHarnessSessionFromBootstrap(true);
    setHarnessPageProtocolVersionFromBootstrap(PROTOCOL_VERSION + 1);
    MockWebSocket.reset();

    const client = createWSClient({
      backend: 'peer-1',
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'ws://127.0.0.1:1/ws', launchId: 'launch-old', remote: true }),
    });

    const threadEvents: unknown[] = [];
    const updateEvents: unknown[] = [];
    const seenVerdicts: Array<string | null> = [];
    client.onHelloChange((h) => seenVerdicts.push(protocolMismatchFromHello(h)?.compatibility ?? null));
    client.subscribe('thread:updated', (d) => threadEvents.push(d));
    client.subscribe('service:update-status', (d) => updateEvents.push(d));

    // Queue state + non-bridge RPC + bridge RPC BEFORE socket opens.
    client.setWatchedThreads(['t-1'], []);
    client.setPresence(true, ['t-1']);
    const preOpenBlocked = client.callByName('GetSettings', []).catch((err) => err);
    const preOpenBridge = client.callByName('GetServiceUpdateStatus', []);

    try {
      await flushMicrotasks();
      const ws = MockWebSocket.instances[0]!;
      ws.acceptOpen(false);
      await flushMicrotasks();

      // Zero frames leave the socket before hello arrives.
      expect(ws.sent).toEqual([]);
      expect(client.getStatus().status).not.toBe('connected');

      // Peer sends outdated hello (PROTOCOL_VERSION < expected PROTOCOL_VERSION + 1).
      ws.pushFrame({
        type: 'hello',
        protocolVersion: PROTOCOL_VERSION,
        backendId: 'b-peer',
        backendName: 'Nexus',
        bundleVersion: 'v0.0.22',
        launchId: 'launch-old',
        capabilities: [],
        replayBaseline: { 'thread:updated': 99, 'service:update-status': 4 },
      });
      await flushMicrotasks();

      expect(client.getProtocolMismatch()).toMatchObject({
        compatibility: 'peer-outdated',
        localProtocol: PROTOCOL_VERSION + 1,
        peerProtocol: PROTOCOL_VERSION,
        peerVersion: 'v0.0.22',
      });
      expect(seenVerdicts).toEqual([null, 'peer-outdated']);

      // Pre-open non-bridge RPC rejects locally and NEVER appeared on the wire.
      expect(isProtocolMismatchError(await preOpenBlocked)).toBe(true);
      // Wire has only: empty watch (bounds server stream), bridge-only replay, and the bridge RPC.
      expect(ws.sent.map((f) => f.type)).toEqual(['watch', 'replay', 'rpc']);
      expect(ws.sent[0]).toEqual({ type: 'watch', threads: [], scopes: [] });
      expect(ws.sent[1]).toEqual({ type: 'replay', lastSeqByChannel: {} });
      const statusFrame = ws.sent[2]!;
      expect(statusFrame.method).toBe('GetServiceUpdateStatus');
      ws.pushFrame({ type: 'rpc', id: statusFrame.id, result: { supervised: true } });
      await expect(preOpenBridge).resolves.toEqual({ supervised: true });

      // Additional watch/presence changes stay suppressed; lease still sends to bound background phones.
      ws.sent.length = 0;
      client.setWatchedThreads(['t-2'], []);
      client.setPresence(false, []);
      expect(ws.sent).toHaveLength(0);
      client.setLease('background');
      expect(ws.sent).toEqual([{ type: 'lease', state: 'background' }]);

      // Bridge RPC by ID also succeeds across peer-outdated.
      ws.sent.length = 0;
      const stepUpPromise = client.callByID(BEGIN_PASSKEY_STEP_UP_ID, []);
      await flushMicrotasks();
      expect(ws.sent).toHaveLength(1);
      expect(ws.sent[0]!.methodId).toBe(BEGIN_PASSKEY_STEP_UP_ID);
      ws.pushFrame({ type: 'rpc', id: ws.sent[0]!.id, result: { ceremonyId: 'c-1' } });
      await expect(stepUpPromise).resolves.toEqual({ ceremonyId: 'c-1' });

      // Inbound events: non-bridge channels are dropped (single and batch), bridge channels deliver.
      ws.pushFrame({ type: 'event', channel: 'thread:updated', seq: 100, data: { id: 't-1' } });
      ws.pushFrame({ type: 'event', channel: 'service:update-status', seq: 5, data: { phase: 'downloading' } });
      ws.pushFrame({
        type: 'batch',
        events: [
          { channel: 'thread:updated', seq: 101, data: { id: 't-2' } },
          { channel: 'service:update-status', seq: 6, data: { phase: 'applying' } },
        ],
      });
      ws.pushFrame({ type: 'replay' });
      expect(threadEvents).toEqual([]);
      expect(updateEvents).toEqual([{ phase: 'downloading' }, { phase: 'applying' }]);
    } finally {
      client.close();
    }
  });

  it('blocks every RPC and drops all inbound events on self-outdated, including pre-open calls', async () => {
    MockWebSocket.reset();
    const client = createWSClient({
      backend: 'peer-2',
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'ws://127.0.0.1:2/ws', launchId: 'launch-newer', remote: true }),
    });

    const threadEvents: unknown[] = [];
    const updateEvents: unknown[] = [];
    client.subscribe('thread:updated', (d) => threadEvents.push(d));
    client.subscribe('service:update-status', (d) => updateEvents.push(d));
    client.setWatchedThreads(['t-1'], []);
    client.setPresence(true, ['t-1']);

    const preOpenOrdinary = client.callByName('GetSettings', []).catch((err) => err);
    const preOpenBridge = client.callByName('GetServiceUpdateStatus', []).catch((err) => err);

    try {
      await flushMicrotasks();
      const ws = MockWebSocket.instances[0]!;
      ws.acceptOpen(false);
      await flushMicrotasks();
      expect(ws.sent).toEqual([]);

      ws.pushFrame({
        type: 'hello',
        protocolVersion: PROTOCOL_VERSION + 1,
        backendId: 'b-peer',
        backendName: 'Nexus',
        bundleVersion: 'v0.2.0',
        launchId: 'launch-newer',
        capabilities: [],
        replayBaseline: { 'thread:updated': 10, 'service:update-status': 2 },
      });
      await flushMicrotasks();

      expect(client.getProtocolMismatch()).toMatchObject({
        compatibility: 'self-outdated',
        localProtocol: PROTOCOL_VERSION,
        peerProtocol: PROTOCOL_VERSION + 1,
      });

      expect(isProtocolMismatchError(await preOpenOrdinary)).toBe(true);
      expect(isProtocolMismatchError(await preOpenBridge)).toBe(true);
      await expect(client.callByID(BEGIN_PASSKEY_STEP_UP_ID, [])).rejects.toSatisfy((err: unknown) => isProtocolMismatchError(err));

      // Only empty watch + background lease leave the wire; zero replay and zero RPCs.
      expect(ws.sent).toEqual([
        { type: 'watch', threads: [], scopes: [] },
        { type: 'lease', state: 'background' },
      ]);

      // Subsequent watch/lease/presence changes send nothing.
      ws.sent.length = 0;
      client.setWatchedThreads(['t-2'], []);
      client.setLease('active');
      client.setPresence(false, []);
      expect(ws.sent).toEqual([]);

      // All inbound events (even bridge channels, single or batch) are dropped.
      ws.pushFrame({ type: 'event', channel: 'thread:updated', seq: 11, data: { id: 't-1' } });
      ws.pushFrame({ type: 'event', channel: 'service:update-status', seq: 3, data: { phase: 'ready' } });
      ws.pushFrame({
        type: 'batch',
        events: [
          { channel: 'thread:updated', seq: 12, data: { id: 't-2' } },
          { channel: 'service:update-status', seq: 4, data: { phase: 'done' } },
        ],
      });
      expect(threadEvents).toEqual([]);
      expect(updateEvents).toEqual([]);
    } finally {
      client.close();
    }
  });

  it('gates a live reconnect when a compatible peer upgrades, then recovers on a subsequent compatible reconnect', async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    MockWebSocket.reset();

    const client = createWSClient({
      backend: 'peer-3',
      WebSocketCtor: FakeCtor,
      bootstrap: async () => ({ wsUrl: 'ws://127.0.0.1:3/ws', launchId: 'launch-1', remote: true }),
      retryOnTransientClose: [{ method: 'SendMessage', why: 'test retryable call across upgrade reconnect' }],
    });
    const replayPhases: string[] = [];
    const threadEvents: unknown[] = [];
    client.onReplay((phase) => replayPhases.push(phase));
    client.subscribe('thread:updated', (d) => threadEvents.push(d));
    client.setWatchedThreads(['t-1'], []);
    client.setPresence(true, ['t-1']);

    try {
      // Socket 1: compatible.
      const ready1 = client.ready();
      await vi.advanceTimersByTimeAsync(0);
      const ws1 = MockWebSocket.instances[0]!;
      ws1.acceptOpen(false);
      ws1.pushFrame({
        type: 'hello',
        protocolVersion: PROTOCOL_VERSION,
        backendId: 'b-peer',
        backendName: 'Nexus',
        bundleVersion: 'v0.1.0',
        launchId: 'launch-1',
        capabilities: [],
      });
      await ready1;
      ws1.pushFrame({ type: 'event', channel: 'thread:updated', seq: 5, data: 'v1' });
      ws1.pushFrame({ type: 'replay' });
      expect(threadEvents).toEqual(['v1']);

      // Queue an allowlisted retryable RPC before the peer restarts on a newer protocol.
      const retryable = client.callByName('SendMessage', ['t-1', 'hi']).catch((err) => err);
      await vi.advanceTimersByTimeAsync(0);
      ws1.triggerClose(1006, 'restarting');

      // Socket 2: peer restarted at PROTOCOL_VERSION + 1 (self-outdated).
      await vi.advanceTimersByTimeAsync(125);
      const ws2 = MockWebSocket.instances[1]!;
      ws2.acceptOpen(false);
      await vi.advanceTimersByTimeAsync(0);
      // Before hello arrives, nothing — not even watch, replay, or the retryable RPC — is written.
      expect(ws2.sent).toEqual([]);

      ws2.pushFrame({
        type: 'hello',
        protocolVersion: PROTOCOL_VERSION + 1,
        backendId: 'b-peer',
        backendName: 'Nexus',
        bundleVersion: 'v0.2.0',
        launchId: 'launch-2',
        capabilities: [],
      });
      await vi.advanceTimersByTimeAsync(0);

      // The previously-queued retryable RPC is rejected with protocol_mismatch and NEVER crosses ws2.
      expect(isProtocolMismatchError(await retryable)).toBe(true);
      expect(ws2.sent).toEqual([
        { type: 'watch', threads: [], scopes: [] },
        { type: 'lease', state: 'background' },
      ]);

      // Socket 3: peer rolls back / client matches again -> full watch, presence, replay & RPCs resume.
      ws2.triggerClose(1006, 'restarting');
      await vi.advanceTimersByTimeAsync(500);
      const ws3 = MockWebSocket.instances[2]!;
      ws3.acceptOpen(false);
      ws3.pushFrame({
        type: 'hello',
        protocolVersion: PROTOCOL_VERSION,
        backendId: 'b-peer',
        backendName: 'Nexus',
        bundleVersion: 'v0.1.0',
        launchId: 'launch-3',
        capabilities: [],
      });
      await vi.advanceTimersByTimeAsync(0);

      expect(client.getProtocolMismatch()).toBeNull();
      expect(ws3.sent.map((f) => f.type)).toEqual(['watch', 'presence', 'replay']);
      expect(ws3.sent[0]).toEqual({ type: 'watch', threads: ['t-1'], scopes: [] });
      // Restarted launchId zeroed the old cursor before replay.
      expect(ws3.sent[2]).toEqual({ type: 'replay', lastSeqByChannel: { 'thread:updated': 0 } });

      ws3.pushFrame({ type: 'event', channel: 'thread:updated', seq: 1, data: 'recovered' });
      ws3.pushFrame({ type: 'replay' });
      expect(threadEvents).toEqual(['v1', 'recovered']);
      expect(replayPhases.at(-1)).toBe('complete');

      ws3.sent.length = 0;
      const okCall = client.callByName('GetSettings', []);
      await vi.advanceTimersByTimeAsync(0);
      expect(ws3.sent).toHaveLength(1);
      expect(ws3.sent[0]!.method).toBe('GetSettings');
      ws3.pushFrame({ type: 'rpc', id: ws3.sent[0]!.id, result: { ok: true } });
      await expect(okCall).resolves.toEqual({ ok: true });
    } finally {
      client.close();
    }
  });
});
