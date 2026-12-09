// runtime.ts is a thin shim over wsClient. These tests verify the
// translation layer — Call.* delegating to the right wsClient method,
// Events.On wrapping data in the {name, data} shape, the Create.*
// factories applying the right per-field shaping. The transport-level
// behaviour (reconnect, replay, gap dispatch) is covered in
// wsClient.test.ts; we don't repeat it here.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

// vi.mock is hoisted above the imports of the file under test, so the
// mock factory cannot close over a top-level const declared in the same
// file. vi.hoisted() lifts the construction alongside the mock so the
// factory can safely read it.
const { mockClient } = vi.hoisted(() => ({
  mockClient: {
    callByID: vi.fn<(id: number, args: unknown[]) => Promise<unknown>>(),
    callByName: vi.fn<(name: string, args: unknown[]) => Promise<unknown>>(),
    subscribe: vi.fn<(channel: string, handler: (data: unknown) => void) => () => void>(),
    installStepUpProver: vi.fn(),
    setDiagnosticsSink: vi.fn(),
    setWatchedThreads: vi.fn(),
    getStatus: vi.fn(() => ({ status: 'connected', nextAttemptAt: null })),
    onReplay: vi.fn(() => () => undefined),
    onStatusChange: vi.fn(() => () => undefined),
    onHelloChange: vi.fn(() => () => undefined),
    close: vi.fn(),
  },
}));

vi.mock('./wsClient', async (importOriginal) => ({
  ...(await importOriginal<typeof import('./wsClient')>()),
  wsClient: mockClient,
  // The runtime shim doesn't import these, but other tests in the same
  // file might — re-export sensible stubs so the resolver doesn't
  // complain.
  DisconnectedError: class extends Error {},
  TransportError: class extends Error {},
  transportGapChannel: 'transport:gap',
  createWSClient: vi.fn(),
  WSClient: vi.fn(),
}));

import { Call, CancellablePromise, Create, Events } from './runtime';
import {
  __attachBackendForTest,
  withBackendTarget,
} from './backends';
import { HOME_DESCRIPTOR } from './manifestBackends';
import {
  __resetEntityIndexForTest,
  terminalBackend,
  noteProject,
  noteThread,
  forgetBackendEntities,
  threadBackend,
} from './entityIndex';
import { setBackendIdentityFromBootstrap } from './backendIdentity';
import { draftPlaceholderId } from '../utils/draftPlaceholderId';

// `src/test/setup.ts` loads the real `wsClient` before this file's
// `vi.mock` registers, so the registry attached home over it. Re-point the
// held entry at the fake before each test instead, the ordering the seam
// exists for: the between-test reset points it back.
beforeEach(() => {
  __attachBackendForTest(HOME_DESCRIPTOR, mockClient as unknown as Parameters<typeof __attachBackendForTest>[1]);
});
import { CancellablePromise as MockCancellablePromise } from '../../test/mocks/wailsio-runtime';

beforeEach(() => {
  mockClient.callByID.mockReset();
  mockClient.callByName.mockReset();
  mockClient.subscribe.mockReset();
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe('Call', () => {
  it('ByID delegates to wsClient.callByID and resolves with the result', async () => {
    mockClient.callByID.mockResolvedValueOnce('hello');
    const promise = Call.ByID(42, 'a', 'b');
    expect(promise).toBeInstanceOf(CancellablePromise);
    await expect(promise).resolves.toBe('hello');
    expect(mockClient.callByID).toHaveBeenCalledWith(42, ['a', 'b']);
  });

  it('sanitizes legacy repository coordinates returned by either call form', async () => {
    const raw = 'https://user:SECRET@github.com/a/b?token=SECRET';
    mockClient.callByID.mockResolvedValueOnce([{ project: { remoteURL: raw } }]);
    await expect(Call.ByID(42)).resolves.toEqual([{ project: { identityError: 'Repository identity has not been verified yet.' } }]);
    mockClient.callByName.mockResolvedValueOnce({ origin: { remoteUrl: raw } });
    await expect(Call.ByName('Read')).resolves.toEqual({ origin: {} });
  });

  it('refuses an absent pinned computer even when only home remains', async () => {
    await expect(withBackendTarget('removed', () => Call.ByID(42, '/same/path')))
      .rejects.toThrow('no longer connected');
    await expect(withBackendTarget('removed', () => Call.ByName('Run', '/same/path')))
      .rejects.toThrow('no longer connected');
    expect(mockClient.callByID).not.toHaveBeenCalled();
    expect(mockClient.callByName).not.toHaveBeenCalled();
  });

  it('refuses a selected-routed call before the selection store installs its resolver', async () => {
    // The selection store arms the route when it loads, and nothing this
    // file imports loads it: this is the transport with no store above it.
    const GET_CLAUDE_SKILLS = 1573335127; // route `selected`
    await expect(Call.ByID(GET_CLAUDE_SKILLS)).rejects.toThrow('selected route resolver not installed');
    expect(mockClient.callByID).not.toHaveBeenCalled();
  });

  it('ByName delegates to wsClient.callByName and rejects on transport error', async () => {
    const err = new Error('boom');
    mockClient.callByName.mockRejectedValueOnce(err);
    const promise = Call.ByName('Foo.Bar', 1);
    expect(promise).toBeInstanceOf(CancellablePromise);
    await expect(promise).rejects.toBe(err);
    expect(mockClient.callByName).toHaveBeenCalledWith('Foo.Bar', [1]);
  });
});

describe('Events.On', () => {
  function captureSubscription(): {
    deliver: (data: unknown, sequence?: number, replayed?: boolean) => void;
    unsubscribe: () => void;
  } {
    let captured: ((data: unknown, sequence?: number, replayed?: boolean) => void) | null = null;
    const unsubscribe = vi.fn();
    mockClient.subscribe.mockImplementation((_channel, handler) => {
      captured = handler;
      return unsubscribe;
    });
    return {
      deliver: (data, sequence, replayed) => {
        if (!captured) throw new Error('nothing subscribed');
        captured(data, sequence, replayed);
      },
      unsubscribe,
    };
  }

  it('subscribes via the transport and invokes the handler with {name, data, origin}', () => {
    const subscription = captureSubscription();

    const handler = vi.fn();
    const off = Events.On('thread:updated', handler);
    expect(mockClient.subscribe).toHaveBeenCalledWith('thread:updated', expect.any(Function));

    subscription.deliver({ id: 'thread-a' });
    expect(handler).toHaveBeenCalledWith({
      name: 'thread:updated',
      data: { id: 'thread-a' },
      // No manifest identity in this test: unknown origin, not a wildcard.
      origin: { backendId: '' },
    });

    off();
    expect(subscription.unsubscribe).toHaveBeenCalled();
  });

  it('sanitizes legacy project events before consumers receive them', () => {
    const subscription = captureSubscription();
    const handler = vi.fn();
    const off = Events.On('project:updated', handler);
    subscription.deliver({ project: { remoteURL: 'https://user:SECRET@github.com/a/b' } });
    expect(handler.mock.calls[0][0].data.project).not.toHaveProperty('remoteURL');
    off();
  });

  it('drops old-owner runtime frames after a move', () => {
    const subscription = captureSubscription();
    const handler = vi.fn();
    const off = Events.On('provider:turn_completed', handler);
    noteThread('moving', '', 0);
    subscription.deliver({ threadId: 'moving' });
    expect(handler).toHaveBeenCalledTimes(1);
    noteThread('moving', 'gpu', 1);
    subscription.deliver({ threadId: 'moving' });
    expect(handler).toHaveBeenCalledTimes(1);
    off();
    __resetEntityIndexForTest();
  });

  it("hands a moved thread's sends-pending frame to its subscriber, which needs the sequence", () => {
    const subscription = captureSubscription();
    const handler = vi.fn();
    const off = Events.On('provider:sends_pending', handler);
    noteThread('moving', 'gpu', 1);
    subscription.deliver({ threadId: 'moving', pending: false }, 7);
    expect(handler).toHaveBeenCalledWith(expect.objectContaining({ data: { threadId: 'moving', pending: false }, sequence: 7 }));
    off();
    __resetEntityIndexForTest();
  });

  it("hands the source's transfer row to its subscriber after the thread moved away", () => {
    const subscription = captureSubscription();
    const handler = vi.fn();
    const off = Events.On('thread:transfer', handler);
    noteThread('moving', 'gpu', 1);
    subscription.deliver({ id: 'op', threadId: 'moving', direction: 'outgoing', phase: 'complete' });
    expect(handler).toHaveBeenCalledWith(expect.objectContaining({ data: expect.objectContaining({ phase: 'complete' }) }));
    off();
    __resetEntityIndexForTest();
  });

  it('stamps each event with the backend the connection identified as', () => {
    setBackendIdentityFromBootstrap('62c8a1de-0a3f-4f4b-9d0a-2b6b1a5b0f11', 'gen-1');
    const subscription = captureSubscription();

    const handler = vi.fn<(ev: { origin?: { backendId: string } }) => void>();
    Events.On('thread:updated', handler);
    subscription.deliver({ id: 'thread-a' });

    expect(handler.mock.calls[0]?.[0].origin).toEqual({
      backendId: '62c8a1de-0a3f-4f4b-9d0a-2b6b1a5b0f11',
    });
  });

  it('hands every frame of one connection the same origin object, sequenced or not', () => {
    setBackendIdentityFromBootstrap('62c8a1de-0a3f-4f4b-9d0a-2b6b1a5b0f11', 'gen-1');
    const subscription = captureSubscription();

    const handler = vi.fn<(ev: { origin?: { backendId: string }; sequence?: number; replayed?: boolean }) => void>();
    Events.On('thread:updated', handler);
    // Every wire frame carries a sequence, so these are the steady state.
    subscription.deliver({ id: 'a' }, 1, false);
    subscription.deliver({ id: 'b' }, 2, true);
    subscription.deliver({ id: 'c' });

    // The frame's own facts are envelope fields: a streaming channel must
    // not mint an origin object per frame.
    const [first, second, third] = handler.mock.calls.map(([ev]) => ev);
    expect(second?.origin).toBe(first?.origin);
    expect(third?.origin).toBe(first?.origin);
    expect(first).toMatchObject({ sequence: 1, replayed: false });
    expect(second).toMatchObject({ sequence: 2, replayed: true });
    expect(third?.sequence).toBeUndefined();
  });
});

describe('Create.Array', () => {
  it('maps each element through the factory', () => {
    const factory = (s: unknown) => Number(s) * 2;
    const wrap = Create.Array(factory);
    expect(wrap([1, 2, 3])).toEqual([2, 4, 6]);
    // Non-array input degrades to an empty array — matches the test
    // mock's identity-degrade behavior.
    expect(wrap(null)).toEqual([]);
  });
});

describe('Create.Struct', () => {
  it('applies each field factory to the named field', () => {
    const factory = Create.Struct({
      count: (s) => Number(s),
      name: (s) => `[${String(s)}]`,
    });
    const out = factory<{ count: number; name: string; raw: string }>(
      { count: '5', name: 'foo', raw: 'untouched' },
    );
    expect(out).toEqual({ count: 5, name: '[foo]', raw: 'untouched' });
  });

  it('returns an empty object for non-object input', () => {
    const factory = Create.Struct({ x: (s) => s });
    expect(factory(null)).toEqual({});
  });
});

describe('Create.Map', () => {
  it('applies the value factory to each entry', () => {
    const map = Create.Map((k) => String(k), (v) => Number(v) + 1);
    expect(map({ a: 1, b: 2 })).toEqual({ a: 2, b: 3 });
  });
});

describe('Create.Nullable', () => {
  it('passes null through and applies the factory otherwise', () => {
    const fn = Create.Nullable((s) => `[${String(s)}]`);
    expect(fn(null)).toBeNull();
    expect(fn(undefined)).toBeNull();
    expect(fn('x')).toBe('[x]');
  });
});

describe('Create.Any / Create.ByteSlice', () => {
  it('Any returns the source unchanged', () => {
    const obj = { x: 1 };
    expect(Create.Any(obj)).toBe(obj);
  });
  it('ByteSlice returns the string or empty string', () => {
    expect(Create.ByteSlice('hello')).toBe('hello');
    expect(Create.ByteSlice(null)).toBe('');
    expect(Create.ByteSlice(123)).toBe('');
  });
});

describe('CancellablePromise', () => {
  it('cancel() returns a resolved CancellablePromise', async () => {
    const p = new CancellablePromise<string>((resolve) => resolve('x'));
    const result = p.cancel();
    expect(result).toBeInstanceOf(CancellablePromise);
    await expect(result).resolves.toBeUndefined();
  });

  it('cancelOn returns the same promise (no-op)', () => {
    const p = new CancellablePromise<string>((resolve) => resolve('x'));
    const ctrl = new AbortController();
    expect(p.cancelOn(ctrl.signal)).toBe(p);
  });

  it('static helpers wrap the underlying Promise.* calls', async () => {
    await expect(CancellablePromise.resolve(7)).resolves.toBe(7);
    await expect(CancellablePromise.reject(new Error('e'))).rejects.toThrow('e');
    await expect(CancellablePromise.all([Promise.resolve(1), Promise.resolve(2)])).resolves.toEqual([1, 2]);
    await expect(CancellablePromise.race([Promise.resolve('a'), Promise.resolve('b')])).resolves.toBe('a');
  });

  it('withResolvers exposes resolve/reject and a CancellablePromise', async () => {
    const { promise, resolve } = CancellablePromise.withResolvers<number>();
    expect(promise).toBeInstanceOf(CancellablePromise);
    resolve(42);
    await expect(promise).resolves.toBe(42);
  });

  // Parity guard: any static helper added to one of these classes MUST
  // land in both. The mock at src/test/mocks/wailsio-runtime.ts and the
  // production shim at lib/transport/runtime.ts are alternate
  // implementations of the same `@wailsio/runtime` surface — drift here
  // means tests pass with shapes production won't accept (or vice
  // versa). Filter out the always-present built-ins so the assertion is
  // about CancellablePromise's own surface.
  it('mock and production CancellablePromise share static surface', () => {
    const builtIns = new Set(['length', 'name', 'prototype']);
    const filter = (s: string) => !builtIns.has(s);
    const prod = Object.getOwnPropertyNames(CancellablePromise).filter(filter).sort();
    const mock = Object.getOwnPropertyNames(MockCancellablePromise).filter(filter).sort();
    expect(mock).toEqual(prod);
  });

  // Static cancel() must resolve, not reject — generated bindings chain
  // .then() onto cancel() defensively, and a rejection there produces
  // unhandled-rejection noise in tests and (in production) hides the
  // genuine error path. See fix #15 in the Phase B review notes.
  it('static cancel() resolves to undefined rather than rejecting', async () => {
    await expect(CancellablePromise.cancel()).resolves.toBeUndefined();
    await expect(MockCancellablePromise.cancel()).resolves.toBeUndefined();
  });
});

// A pinned call is still a call that can MINT an id. The pin names the
// machine, which is exactly the fact the index wants, so the pinned path
// has to index its answer the way the routed path does. Skipping it left
// the minted id unknown, and the NEXT call about it resolved home.
describe('Call.ByID indexes what a pinned call answers with', () => {
  const REMOTE = 'laptop';
  const GIT_STATUS_SUBSCRIBE = 3282404643;
  const LIST_TERMINALS = 2445206506;
  const OPEN_TERMINAL = 2247958725;

  function remoteClient(result: unknown) {
    const callByID = vi.fn(async (_method: number, _args: unknown[]) => result);
    __attachBackendForTest(
      {
        id: REMOTE,
        backendId: '99999999-8888-4777-8666-555555555555',
        name: 'Laptop',
        wsUrl: 'ws://localhost:3000/ws/backend/laptop',
        bootstrapUrl: '/bootstrap/laptop.json',
      },
      {
        callByID,
        callByName: vi.fn(),
        subscribe: vi.fn(() => () => undefined),
        installStepUpProver: vi.fn(),
        setDiagnosticsSink: vi.fn(),
    setWatchedThreads: vi.fn(),
        setLease: vi.fn(),
        getStatus: vi.fn(() => ({ status: 'connected', nextAttemptAt: null })),
        onReplay: vi.fn(() => () => undefined),
    onStatusChange: vi.fn(() => () => undefined),
        getHello: vi.fn(() => null),
        onHelloChange: vi.fn(() => () => undefined),
        close: vi.fn(),
      } as never,
    );
    return callByID;
  }

  beforeEach(() => {
    __attachBackendForTest(HOME_DESCRIPTOR, mockClient as unknown as Parameters<typeof __attachBackendForTest>[1]);
  });

  // A tracker board subscribe goes to the computer that owns its project,
  // and a call on its handle to the computer it is pinned to.
  it('routes a tracker board subscribe by its project and its handle by the pin', async () => {
    const SUBSCRIBE_TRACKER_BOARD = 2857898243;
    const TRACKER_BOARD_PATCH = 2847247437;
    const callByID = remoteClient({ id: 'handle-1' });
    __resetEntityIndexForTest();
    noteProject('project-on-laptop', REMOTE);
    await Call.ByID(SUBSCRIBE_TRACKER_BOARD, 'project-on-laptop', 'conn', '7', []);
    await withBackendTarget(REMOTE, () => Call.ByID(TRACKER_BOARD_PATCH, 'handle-1', [], ['10001'], { lifetime: 0, revision: 0 }));
    expect(callByID.mock.calls.map(([method]) => method)).toEqual([SUBSCRIBE_TRACKER_BOARD, TRACKER_BOARD_PATCH]);
    expect(mockClient.callByID).not.toHaveBeenCalled();
    __resetEntityIndexForTest();
  });

  // A ticket subscribe and every call naming a tracker connection go to
  // the computer they are pinned to, as does a call on the ticket's handle.
  it('routes a tracker ticket subscribe, a write and its handle by the pin', async () => {
    const SUBSCRIBE_TRACKER_TICKET = 3193179933;
    const ADD_TRACKER_COMMENT = 790914661;
    const TRACKER_TICKET = 105684651;
    const callByID = remoteClient({ id: 'handle-1' });
    await withBackendTarget(REMOTE, () => Call.ByID(SUBSCRIBE_TRACKER_TICKET, 'conn', '10101'));
    await withBackendTarget(REMOTE, () => Call.ByID(ADD_TRACKER_COMMENT, 'conn', { issue: '10101', markdown: 'x' }));
    await withBackendTarget(REMOTE, () => Call.ByID(TRACKER_TICKET, 'handle-1'));
    expect(callByID.mock.calls.map(([method]) => method)).toEqual([SUBSCRIBE_TRACKER_TICKET, ADD_TRACKER_COMMENT, TRACKER_TICKET]);
    expect(mockClient.callByID).not.toHaveBeenCalled();
  });

  it('notes a single minted id against the pinned backend', async () => {
    const callByID = remoteClient({ terminalID: 'term-1' });

    await withBackendTarget(REMOTE, () => Call.ByID(OPEN_TERMINAL, 't1', {}));

    expect(callByID).toHaveBeenCalledTimes(1);
    expect(terminalBackend('term-1')).toBe(REMOTE);
  });

  // From 1078249699 on they name a subscription id, which every caller
  // pins: the PR updates', git status's and a tracker board's or ticket's
  // (TrackerBoard, TrackerSectionRows, TrackerBoardPatch,
  // SetTrackerSubscriptionVisible, RefreshTrackerSubscription,
  // ReleaseTrackerSubscription, TrackerTicket,
  // MintTrackerAttachmentDownloadTicket). The rest name a tracker
  // connection, which every caller pins too.
  it.each([
    1098302047, 3632185196, 1186337974, 70120675, 1078249699, 2888550814, 3263989430,
    3524633257, 4150293291, 2847247437, 2154788414, 247632441, 1393115131, 105684651, 3749273758,
    611052833, 3921109066, 2967721565, 21628411, 1424176184, 1347598600, 4215069807, 2816087609, 2450480430, 3193179933, 118334031, 2749961211, 440800234, 3632796459, 3346989894, 1109598697, 2754714292, 2194444141, 1584024747, 1808895141, 3981856226, 2133356294, 3688074763, 2301582015, 4067581165, 3001763889, 759363647, 1961738625, 3259977090, 790914661, 3416415152, 1742610839, 4036611847, 1599312374, 2437411241,
  ])('refuses unknown entity ownership with two computers for method %s', async (method) => {
    const callByID = remoteClient(null);
    await expect(Call.ByID(method, 'unseen')).rejects.toThrow('computer that owns');
    expect(callByID).not.toHaveBeenCalled();
    expect(mockClient.callByID).not.toHaveBeenCalled();
  });

  describe('a draft placeholder thread id', () => {
    const PROJECT = '5b0c1e7a-2f3d-4c8e-9a61-0d4f7b2e8c13';
    const CLOSE_THREAD_TERMINALS = 1705768020;
    const MOVE_THREAD_TERMINALS = 3013708277;

    beforeEach(() => {
      mockClient.callByID.mockResolvedValue(null);
    });

    it.each([
      ['OpenTerminal', OPEN_TERMINAL],
      ['ListTerminals', LIST_TERMINALS],
      ['CloseThreadTerminals', CLOSE_THREAD_TERMINALS],
      ['MoveThreadTerminals', MOVE_THREAD_TERMINALS],
    ])('routes %s to the computer of the project it names', async (_name, method) => {
      const remote = remoteClient(null);
      noteProject(PROJECT, REMOTE);
      await Call.ByID(method, draftPlaceholderId('main', PROJECT, 'chat'), 'arg');
      expect(remote).toHaveBeenCalledTimes(1);
      expect(mockClient.callByID).not.toHaveBeenCalled();

      noteProject(PROJECT, '');
      await Call.ByID(method, draftPlaceholderId('main', PROJECT, 'chat'), 'arg');
      expect(mockClient.callByID).toHaveBeenCalledTimes(1);
      expect(remote).toHaveBeenCalledTimes(1);
    });

    it('is refused while its project has no known computer', async () => {
      const remote = remoteClient(null);
      await expect(Call.ByID(OPEN_TERMINAL, draftPlaceholderId('main', PROJECT, 'chat'), {})).rejects.toThrow('computer that owns');
      expect(remote).not.toHaveBeenCalled();
      expect(mockClient.callByID).not.toHaveBeenCalled();
    });

    it('leaves other thread ids routed by their thread', async () => {
      const remote = remoteClient(null);
      noteProject(PROJECT, REMOTE);
      const unprefixed = draftPlaceholderId('pane-2', PROJECT, 'chat').slice('draft:'.length);
      await expect(Call.ByID(LIST_TERMINALS, unprefixed)).rejects.toThrow('computer that owns');
      noteThread(unprefixed, '');
      await Call.ByID(LIST_TERMINALS, unprefixed);
      expect(mockClient.callByID).toHaveBeenCalledTimes(1);
      expect(remote).not.toHaveBeenCalled();
    });
  });

  it('opens a hidden workflow thread on the computer that supplied the run map', async () => {
    const callByID = remoteClient({ runs: [{ itemId: 'child', phases: [{ threadId: 'phase-thread' }], units: [{ threadId: 'unit-thread' }] }] });
    await withBackendTarget(REMOTE, () => Call.ByID(4156752389, 'root'));
    await Call.ByID(1098302047, 'phase-thread');
    await Call.ByID(1098302047, 'unit-thread');
    await Call.ByID(70120675, 'child');
    expect(callByID.mock.calls.map(([id]) => id)).toEqual([4156752389, 1098302047, 1098302047, 70120675]);
    expect(mockClient.callByID).not.toHaveBeenCalled();
  });

  it('notes every row of a pinned list call', async () => {
    remoteClient([{ terminalID: 'term-a' }, { terminalID: 'term-b' }]);

    await withBackendTarget(REMOTE, () => Call.ByID(LIST_TERMINALS, 't1'));

    expect(terminalBackend('term-a')).toBe(REMOTE);
    expect(terminalBackend('term-b')).toBe(REMOTE);
  });

  it.each(['pinned', 'all', 'single'] as const)('drops an old ownership reply on the %s path after the new computer is forgotten', async (path) => {
    const oldRows = [{ id: 'moving', ownershipEpoch: 0 }];
    let finish!: (rows: typeof oldRows) => void;
    const pending = new Promise<typeof oldRows>((resolve) => { finish = resolve; });
    if (path !== 'single') remoteClient([]);
    mockClient.callByID.mockReturnValueOnce(pending);
    noteThread('moving', '', 0);
    const call = path === 'pinned' ? withBackendTarget('', () => Call.ByID(1090132042)) : Call.ByID(1090132042);
    noteThread('moving', 'destination', 1);
    forgetBackendEntities('destination');
    finish(oldRows);
    if (path === 'all') await expect(call).resolves.toEqual([]);
    else await expect(call).rejects.toThrow('ownership changed');
    expect(threadBackend('moving')).toBeUndefined();
  });

  it('hands the caller the result untouched', async () => {
    remoteClient({ id: 'sub-1', extra: 7 });

    const result = await withBackendTarget(REMOTE, () => Call.ByID(GIT_STATUS_SUBSCRIBE, 'p1'));

    expect(result).toEqual({ id: 'sub-1', extra: 7 });
  });
});
