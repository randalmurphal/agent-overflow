import { afterEach, describe, expect, it } from 'vitest';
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
import { classifyProtocol, normalizeProtocolVersion } from './protocol';
import { BEGIN_PASSKEY_STEP_UP_ID } from './stepUp';
import { createWSClient, isProtocolMismatchError } from './wsClient';

async function connectedClient() {
  MockWebSocket.reset();
  const client = createWSClient({
    backend: 'peer-1',
    WebSocketCtor: FakeCtor,
    bootstrap: async () => ({ wsUrl: 'ws://127.0.0.1:1/ws', launchId: 'launch-1' }),
  });
  const ready = client.ready();
  await flushMicrotasks();
  const ws = MockWebSocket.instances[0]!;
  ws.acceptOpen();
  await ready;
  await flushMicrotasks();
  ws.sent.length = 0;
  return { client, ws };
}

afterEach(() => {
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
  it('gates non-bridge RPCs and state frames on peer-outdated while allowing //ao:bridge calls and recovering on upgrade', async () => {
    setHarnessSessionFromBootstrap(true);
    setHarnessPageProtocolVersionFromBootstrap(PROTOCOL_VERSION + 1);

    const { client, ws } = await connectedClient();
    try {
      const seenMismatches: Array<string | null> = [];
      client.onProtocolMismatchChange((m) => seenMismatches.push(m?.compatibility ?? null));

      // Server sends hello at PROTOCOL_VERSION (< expected PROTOCOL_VERSION + 1).
      ws.pushFrame({
        type: 'hello',
        protocolVersion: PROTOCOL_VERSION,
        backendId: 'b-peer',
        backendName: 'Nexus',
        bundleVersion: 'v0.0.22',
        launchId: 'launch-old',
        capabilities: [],
      });

      expect(client.getProtocolMismatch()).toMatchObject({
        compatibility: 'peer-outdated',
        localProtocol: PROTOCOL_VERSION + 1,
        peerProtocol: PROTOCOL_VERSION,
        peerVersion: 'v0.0.22',
      });
      expect(seenMismatches).toEqual([null, 'peer-outdated']);

      // Non-bridge RPCs reject locally with protocol_mismatch and send zero frames.
      const blocked = client.callByName('GetSettings', []);
      await expect(blocked).rejects.toSatisfy((err: unknown) => isProtocolMismatchError(err));
      expect(ws.sent).toHaveLength(0);

      // Watch, lease, and presence frames are suppressed while mismatched.
      client.setWatchedThreads(['t-1'], []);
      client.setLease('background');
      client.setPresence(true, ['t-1']);
      expect(ws.sent).toHaveLength(0);

      // Bridge RPCs (by name AND by id) still cross the wire and resolve.
      const statusPromise = client.callByName('GetServiceUpdateStatus', []);
      await flushMicrotasks();
      expect(ws.sent).toHaveLength(1);
      const statusFrame = ws.sent[0]!;
      expect(statusFrame.method).toBe('GetServiceUpdateStatus');
      ws.pushFrame({ type: 'rpc', id: statusFrame.id, result: { supervised: true } });
      await expect(statusPromise).resolves.toEqual({ supervised: true });

      const stepUpPromise = client.callByID(BEGIN_PASSKEY_STEP_UP_ID, []);
      await flushMicrotasks();
      expect(ws.sent).toHaveLength(2);
      const stepUpFrame = ws.sent[1]!;
      expect(stepUpFrame.methodId).toBe(BEGIN_PASSKEY_STEP_UP_ID);
      ws.pushFrame({ type: 'rpc', id: stepUpFrame.id, result: { ceremonyId: 'c-1' } });
      await expect(stepUpPromise).resolves.toEqual({ ceremonyId: 'c-1' });

      // Peer upgrades and sends a compatible hello: gate clears and state frames restate.
      ws.sent.length = 0;
      ws.pushFrame({
        type: 'hello',
        protocolVersion: PROTOCOL_VERSION + 1,
        backendId: 'b-peer',
        backendName: 'Nexus',
        bundleVersion: 'v0.1.0',
        launchId: 'launch-new',
        capabilities: [],
      });
      expect(client.getProtocolMismatch()).toBeNull();
      expect(ws.sent.map((f) => f.type)).toEqual(['watch', 'lease', 'presence']);

      // Non-bridge RPCs work again.
      ws.sent.length = 0;
      const settingsPromise = client.callByName('GetSettings', []);
      await flushMicrotasks();
      expect(ws.sent).toHaveLength(1);
      expect(ws.sent[0]!.method).toBe('GetSettings');
      ws.pushFrame({ type: 'rpc', id: ws.sent[0]!.id, result: { ok: true } });
      await expect(settingsPromise).resolves.toEqual({ ok: true });
    } finally {
      client.close();
    }
  });

  it('blocks every RPC including bridge methods on self-outdated', async () => {
    const { client, ws } = await connectedClient();
    try {
      ws.pushFrame({
        type: 'hello',
        protocolVersion: PROTOCOL_VERSION + 1,
        backendId: 'b-peer',
        backendName: 'Nexus',
        bundleVersion: 'v0.2.0',
        launchId: 'launch-newer',
        capabilities: [],
      });

      expect(client.getProtocolMismatch()).toMatchObject({
        compatibility: 'self-outdated',
        localProtocol: PROTOCOL_VERSION,
        peerProtocol: PROTOCOL_VERSION + 1,
      });

      await expect(client.callByName('GetSettings', [])).rejects.toSatisfy((err: unknown) => isProtocolMismatchError(err));
      await expect(client.callByName('GetServiceUpdateStatus', [])).rejects.toSatisfy((err: unknown) => isProtocolMismatchError(err));
      await expect(client.callByID(BEGIN_PASSKEY_STEP_UP_ID, [])).rejects.toSatisfy((err: unknown) => isProtocolMismatchError(err));
      client.setWatchedThreads(['t-1'], []);
      client.setLease('background');
      client.setPresence(true, ['t-1']);
      expect(ws.sent).toHaveLength(0);
    } finally {
      client.close();
    }
  });
});
