import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import type { ComputerRouteContext } from './computerRoutes';

const mocks = vi.hoisted(() => ({ supported: vi.fn(), probe: vi.fn(), pinned: vi.fn() }));
vi.mock('../native/computerRouteProbe', () => ({ canVerifyComputerRoutes: mocks.supported, verifyComputerRoute: mocks.probe }));
vi.mock('../native/networkHttp', () => ({ pinnedFetch: mocks.pinned }));
const primary = { endpoint: 'https://original.test', certFingerprint: `sha256:${'a'.repeat(64)}` };
const alternate = { endpoint: 'https://192.168.1.4:8443', certFingerprint: `sha256:${'b'.repeat(64)}` };
const publicRoute = { endpoint: 'https://gpu.tailnet.test' };
const context = (): ComputerRouteContext => ({ backend: 'gpu', backendId: 'gpu', sessionId: 'pair-1', primary, current: () => true });
const request = `${primary.endpoint}/auth/token/recover`;
beforeEach(() => {
  vi.resetModules(); vi.resetAllMocks(); localStorage.clear();
  mocks.supported.mockResolvedValue(true);
  mocks.probe.mockResolvedValue(undefined);
  mocks.pinned.mockImplementation(async () => new Response('{}'));
});
afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals(); vi.useRealTimers(); });

it('surfaces a lost POST reply once, then switches the next request without changing its body or identity', async () => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  await routes.learnComputerRoutes(ctx, [alternate]);
  const original = vi.fn<typeof fetch>().mockRejectedValue(new TypeError('reply lost'));
  const body = new Blob(['the original file']);
  const init = { method: 'POST', body, headers: { 'X-AO-Session': 'credential' } };
  await expect(routes.fetchComputerRoute(ctx, original, request, init)).rejects.toThrow('reply lost');
  expect(mocks.probe).not.toHaveBeenCalled();
  expect(mocks.pinned).not.toHaveBeenCalled();
  const response = await routes.fetchComputerRoute(ctx, original, request, init);
  expect(original).toHaveBeenCalledTimes(1);
  expect(mocks.pinned).toHaveBeenCalledWith(`${alternate.endpoint}/auth/token/recover`, init, alternate.certFingerprint);
  expect(mocks.pinned.mock.calls[0][1].body).toBe(body);
  expect(routes.computerResponseURL(response, request)).toBe(`${alternate.endpoint}/auth/token/recover`);
  expect(routes.computerSocketRoute(ctx, 'wss://original.test/ws?t=one-use')).toEqual({ url: 'wss://192.168.1.4:8443/ws?t=one-use', pin: alternate.certFingerprint });
});

it('coalesces selection, bypasses a stalled route, and cancels losers', async () => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  await routes.learnComputerRoutes(ctx, [alternate, publicRoute]);
  routes.failComputerRoute(ctx, primary.endpoint);
  mocks.probe.mockImplementation((route, _id, signal: AbortSignal) => route.endpoint === alternate.endpoint ? Promise.resolve() : new Promise((_resolve, reject) => signal.addEventListener('abort', () => reject(signal.reason), { once: true })));
  const original = vi.fn<typeof fetch>();
  await Promise.all(Array.from({ length: 12 }, () => routes.fetchComputerRoute(ctx, original, request)));
  expect(mocks.probe).toHaveBeenCalledTimes(3);
  expect(mocks.probe.mock.calls.every((call) => call[2].aborted)).toBe(true);
  expect(mocks.pinned).toHaveBeenCalledTimes(12);
  expect(original).not.toHaveBeenCalled();
});

it('does not let one cancelled request cancel the shared selection', async () => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  await routes.learnComputerRoutes(ctx, [alternate]);
  routes.failComputerRoute(ctx, primary.endpoint);
  let release!: () => void;
  mocks.probe.mockImplementation((route) => route.endpoint === alternate.endpoint ? new Promise<void>((resolve) => { release = resolve; }) : Promise.reject(new Error('offline')));
  const controller = new AbortController();
  const first = routes.fetchComputerRoute(ctx, vi.fn(), request, { signal: controller.signal });
  const rejected = expect(first).rejects.toThrow('cancelled');
  const second = routes.fetchComputerRoute(ctx, vi.fn(), request);
  await vi.waitFor(() => expect(release).toBeTypeOf('function'));
  controller.abort(new Error('cancelled'));
  await rejected;
  release();
  await second;
  expect(mocks.pinned).toHaveBeenCalledTimes(1);
});

it('refuses all failed identity checks before any credential reaches a candidate', async () => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  await routes.learnComputerRoutes(ctx, [alternate]);
  routes.failComputerRoute(ctx, primary.endpoint);
  mocks.probe.mockRejectedValue(new Error('wrong computer or certificate'));
  const original = vi.fn<typeof fetch>();
  await expect(routes.fetchComputerRoute(ctx, original, request)).rejects.toThrow('The computer did not answer at any verified address.');
  expect(original).not.toHaveBeenCalled();
  expect(mocks.pinned).not.toHaveBeenCalled();
});

it('uses WebPKI for a public route without inheriting the original private pin', async () => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  await routes.learnComputerRoutes(ctx, [publicRoute]);
  routes.failComputerRoute(ctx, primary.endpoint);
  const publicFetch = vi.fn().mockResolvedValue(new Response('{}'));
  vi.stubGlobal('fetch', publicFetch);
  await routes.fetchComputerRoute(ctx, vi.fn(), request);
  expect(publicFetch).toHaveBeenCalledWith(`${publicRoute.endpoint}/auth/token/recover`, undefined);
  expect(mocks.pinned).not.toHaveBeenCalled();
  expect(routes.computerSocketRoute(ctx, 'wss://original.test/ws')?.pin).toBeUndefined();
});

it('re-verifies the saved last route after reload and discards hints belonging to a previous pairing', async () => {
  let routes = await import('./computerRoutes');
  const ctx = context();
  await routes.learnComputerRoutes(ctx, [alternate]);
  routes.failComputerRoute(ctx, primary.endpoint);
  await routes.fetchComputerRoute(ctx, vi.fn(), request);
  vi.resetModules(); mocks.probe.mockClear();
  mocks.probe.mockImplementation((route) => route.endpoint === primary.endpoint ? Promise.reject(new Error('offline')) : Promise.resolve());
  routes = await import('./computerRoutes');
  await routes.fetchComputerRoute(ctx, vi.fn(), request);
  expect(mocks.probe).toHaveBeenCalled();
  mocks.probe.mockClear();
  const newPair = { ...ctx, sessionId: 'pair-2' };
  const original = vi.fn<typeof fetch>().mockResolvedValue(new Response('{}'));
  await routes.fetchComputerRoute(newPair, original, request);
  expect(original).toHaveBeenCalledTimes(1);
  expect(mocks.probe).not.toHaveBeenCalled();
});

it('fences removal during selection and leaves another computer usable', async () => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  await routes.learnComputerRoutes(ctx, [alternate]);
  routes.failComputerRoute(ctx, primary.endpoint);
  let release!: () => void;
  mocks.probe.mockImplementation((route) => route.endpoint === alternate.endpoint ? new Promise<void>((resolve) => { release = resolve; }) : Promise.reject(new Error('offline')));
  const pending = routes.fetchComputerRoute(ctx, vi.fn(), request);
  const rejected = expect(pending).rejects.toThrow('pairing changed');
  await vi.waitFor(() => expect(release).toBeTypeOf('function'));
  routes.forgetComputerRoutes(ctx.backend);
  release();
  await rejected;
  expect(mocks.pinned).not.toHaveBeenCalled();
  const original = vi.fn<typeof fetch>().mockResolvedValue(new Response('{}'));
  await routes.fetchComputerRoute({ ...ctx, backend: 'other', backendId: 'other' }, original, request);
  expect(original).toHaveBeenCalledTimes(1);
});

it('checks request credentials after selection without binding future requests to their old generation', async () => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  const original = vi.fn<typeof fetch>().mockResolvedValue(new Response('{}'));
  await expect(routes.fetchComputerRoute({ ...ctx, beforeRequest: () => { throw new Error('session changed'); } }, original, request)).rejects.toThrow('session changed');
  await routes.fetchComputerRoute(ctx, original, request);
  expect(original).toHaveBeenCalledTimes(1);
});

it('says a request that failed before it left was not sent, and one that failed after it left was', async () => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  const original = vi.fn<typeof fetch>().mockRejectedValue(new TypeError('connection reset'));
  const before = [
    routes.fetchComputerRoute({ ...ctx, beforeRequest: () => { throw new Error('Computer session changed. Reconnect to continue.'); } }, original, request),
    routes.fetchComputerRoute({ ...ctx, current: () => false }, original, request),
  ];
  for (const failed of before) {
    const err = await failed.catch((e: unknown) => e);
    expect((err as Error).name).toBe('RequestNotSentError');
  }
  expect(original).not.toHaveBeenCalled();
  // No route to select: nothing left.
  await routes.learnComputerRoutes(ctx, [alternate]);
  routes.failComputerRoute(ctx, primary.endpoint);
  mocks.probe.mockRejectedValue(new Error('offline'));
  const unrouted = await routes.fetchComputerRoute(ctx, original, request).catch((e: unknown) => e);
  expect((unrouted as Error).name).toBe('RequestNotSentError');
  expect((unrouted as Error).message).toBe('The computer did not answer at any verified address.');
  // The app's namer names the computer in it.
  const { installComputerNamer } = await import('./disconnectWording');
  installComputerNamer((key) => (key === 'gpu' ? { name: 'GPU box', local: false } : null));
  const named = await routes.fetchComputerRoute(ctx, original, request).catch((e: unknown) => e);
  expect((named as Error).message).toBe('GPU box did not answer at any verified address.');
  installComputerNamer(null);

  const after = await routes.fetchComputerRoute({ ...context(), backend: 'other', backendId: 'other' }, original, request).catch((e: unknown) => e);
  expect((after as Error).name).toBe('TypeError');
});

it.each([
  ['a direct request', false],
  ['a verified request', true],
])('sends %s in the same turn as its last pairing check', async (_name, verifiable) => {
  const routes = await import('./computerRoutes');
  mocks.supported.mockResolvedValue(verifiable);
  // The pairing changes in the first microtask after the last check passes.
  let paired = true;
  const ctx: ComputerRouteContext = {
    ...context(),
    current: () => paired,
    beforeRequest: () => {
      if (!paired) throw new Error('Computer session changed. Reconnect to continue.');
      queueMicrotask(() => { paired = false; });
    },
  };
  const pairedWhenSent: boolean[] = [];
  const original = vi.fn<typeof fetch>().mockImplementation(async () => {
    pairedWhenSent.push(paired);
    return new Response('{}');
  });
  await routes.fetchComputerRoute(ctx, original, request, { method: 'PUT', body: 'the file' });
  expect(pairedWhenSent).toEqual([true]);
});

it('does not enable route selection in an older APK or for an unrelated request origin', async () => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  mocks.supported.mockResolvedValue(false);
  await routes.learnComputerRoutes(ctx, [alternate]);
  const original = vi.fn<typeof fetch>().mockResolvedValue(new Response('{}'));
  await routes.fetchComputerRoute(ctx, original, request);
  expect(mocks.probe).not.toHaveBeenCalled();
  expect(localStorage.length).toBe(0);
  mocks.supported.mockResolvedValue(true);
  await expect(routes.fetchComputerRoute(ctx, original, 'https://unrelated.test/auth/token')).rejects.toThrow('does not belong');
  expect(original).toHaveBeenCalledTimes(1);
});

it('keeps reconnecting to an older host without advertisements after its socket fails', async () => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  const original = vi.fn<typeof fetch>().mockImplementation(async () => new Response('{}'));
  await routes.fetchComputerRoute(ctx, original, request);
  routes.failComputerRoute(ctx, primary.endpoint);
  await routes.fetchComputerRoute(ctx, original, request);
  expect(routes.computerSocketRoute(ctx, 'wss://original.test/ws')?.url).toBe('wss://original.test/ws');
  expect(() => routes.computerSocketRoute(ctx, 'wss://user:secret@original.test/ws')).toThrow('Invalid computer socket');
  expect(() => routes.computerSocketRoute(ctx, 'wss://original.test/ws#fragment')).toThrow('Invalid computer socket');
  expect(mocks.probe).not.toHaveBeenCalled();
});

it('keeps authenticated candidates usable when saving optional address hints fails', async () => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  localStorage.setItem('draft', 'unfinished message');
  vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new Error('Quota exceeded'); });
  await routes.learnComputerRoutes(ctx, [alternate]);
  routes.failComputerRoute(ctx, primary.endpoint);
  await routes.fetchComputerRoute(ctx, vi.fn(), request);
  expect(mocks.pinned).toHaveBeenCalledTimes(1);
  expect(localStorage.getItem('draft')).toBe('unfinished message');
});

it('repairs a new address without sending a credential or changing the paired origin', async () => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  const endpoint = 'https://192.168.1.55:9443';
  expect(await routes.repairComputerAddress(ctx, endpoint)).toBe(endpoint);
  expect(mocks.pinned).not.toHaveBeenCalled();
  expect(mocks.probe).toHaveBeenCalledWith({ endpoint, certFingerprint: primary.certFingerprint }, ctx.backendId, expect.any(AbortSignal));
  const held = JSON.parse(localStorage.getItem('agent-overflow:computerRoutes:gpu')!);
  expect(held).toMatchObject({ sessionId: ctx.sessionId, primary, lastEndpoint: endpoint });
  await routes.fetchComputerRoute(ctx, vi.fn(), request);
  expect(mocks.pinned).toHaveBeenCalledWith(`${endpoint}/auth/token/recover`, undefined, primary.certFingerprint);
});

it.each(['removed', 'trust-replaced'])('rejects a delayed address repair after the computer is %s', async (change) => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  let release!: () => void;
  mocks.probe.mockImplementation(() => new Promise<void>((resolve) => { release = resolve; }));
  const pending = routes.repairComputerAddress(ctx, alternate.endpoint);
  const rejected = expect(pending).rejects.toThrow(change === 'removed' ? 'pairing changed' : 'trust changed');
  await vi.waitFor(() => expect(release).toBeTypeOf('function'));
  if (change === 'removed') routes.forgetComputerRoutes(ctx.backend);
  else await routes.learnComputerRoutes(ctx, [{ ...primary, certFingerprint: alternate.certFingerprint }]);
  release();
  await rejected;
  expect(mocks.pinned).not.toHaveBeenCalled();
  expect(localStorage.getItem('agent-overflow:computerRoutes:gpu') ?? '').not.toContain(alternate.endpoint);
});

it('allows a cold VPN route to take several seconds without timing out every retry', async () => {
  vi.useFakeTimers();
  const routes = await import('./computerRoutes');
  const ctx = context();
  await routes.learnComputerRoutes(ctx, [publicRoute]);
  routes.failComputerRoute(ctx, primary.endpoint);
  mocks.probe.mockImplementation((route, _id, signal: AbortSignal) => new Promise<void>((resolve, reject) => {
    const timer = route.endpoint === publicRoute.endpoint ? setTimeout(resolve, 3000) : undefined;
    signal.addEventListener('abort', () => { clearTimeout(timer); reject(signal.reason); }, { once: true });
  }));
  const send = vi.fn().mockResolvedValue(new Response('{}'));
  vi.stubGlobal('fetch', send);
  const requestResult = routes.fetchComputerRoute(ctx, vi.fn(), request).then(() => 'connected', () => 'failed');
  await vi.advanceTimersByTimeAsync(3100);
  expect(await requestResult).toBe('connected');
  expect(send).toHaveBeenCalledOnce();
  expect(mocks.probe.mock.calls.every((call) => call[2].aborted)).toBe(true);
});

it('reuses the verified just-failed route after a short grace while dead candidates still hang', async () => {
  vi.useFakeTimers();
  const routes = await import('./computerRoutes');
  const ctx = context();
  await routes.learnComputerRoutes(ctx, [alternate]);
  routes.failComputerRoute(ctx, primary.endpoint);
  mocks.probe.mockImplementation((route, _id, signal: AbortSignal) => new Promise<void>((resolve, reject) => {
    // The active route (a tailnet flap just reset its socket) verifies in
    // 100ms; the LAN candidate is unroutable and hangs until aborted.
    const timer = route.endpoint === primary.endpoint ? setTimeout(resolve, 100) : undefined;
    signal.addEventListener('abort', () => { clearTimeout(timer); reject(signal.reason); }, { once: true });
  }));
  const original = vi.fn<typeof fetch>().mockResolvedValue(new Response('{}'));
  const pending = routes.fetchComputerRoute(ctx, original, request).then(() => 'connected', () => 'failed');
  // Grace for a live alternative, not the 20s deadline the hung probe holds.
  await vi.advanceTimersByTimeAsync(1_300);
  expect(await pending).toBe('connected');
  expect(original).toHaveBeenCalledWith(request, undefined);
  expect(mocks.pinned).not.toHaveBeenCalled();
  expect(mocks.probe.mock.calls.every((call) => call[2].aborted)).toBe(true);
});

it('bounds stalled route selection and cancels every probe without sending credentials', async () => {
  vi.useFakeTimers();
  const routes = await import('./computerRoutes');
  const ctx = context();
  await routes.learnComputerRoutes(ctx, [publicRoute]);
  routes.failComputerRoute(ctx, primary.endpoint);
  mocks.probe.mockImplementation((_route, _id, signal: AbortSignal) => new Promise<void>((_resolve, reject) => {
    signal.addEventListener('abort', () => reject(signal.reason), { once: true });
  }));
  const send = vi.fn();
  vi.stubGlobal('fetch', send);
  const pending = routes.fetchComputerRoute(ctx, vi.fn(), request).then(() => 'connected', () => 'failed');
  await vi.advanceTimersByTimeAsync(20_100);
  expect(await pending).toBe('failed');
  expect(send).not.toHaveBeenCalled();
  expect(mocks.probe.mock.calls.every((call) => call[2].aborted)).toBe(true);
});

it('enforces origin binding and current pairing on the unverified fallback route', async () => {
  mocks.supported.mockResolvedValue(false);
  const routes = await import('./computerRoutes');
  const send = vi.fn<typeof fetch>().mockResolvedValue(new Response('{}'));

  await expect(
    routes.fetchComputerRoute(context(), send, 'https://old.example.test/bootstrap.json'),
  ).rejects.toThrow(/Request does not belong to this computer/);
  expect(send).not.toHaveBeenCalled();

  const staleCtx: ComputerRouteContext = { ...context(), current: () => false };
  await expect(
    routes.fetchComputerRoute(staleCtx, send, `${primary.endpoint}/bootstrap.json`),
  ).rejects.toThrow(/Computer pairing changed/);
  expect(send).not.toHaveBeenCalled();
});

it('resolves to the fallback when every probe rejects without leaking unhandled rejections', async () => {
  const unhandled: unknown[] = [];
  const handler = (err: unknown) => unhandled.push(err);
  process.on('unhandledRejection', handler);
  try {
    const routes = await import('./computerRoutes');
    const ctx = context();
    await routes.learnComputerRoutes(ctx, [alternate, publicRoute]);
    routes.failComputerRoute(ctx, primary.endpoint);
    mocks.probe.mockRejectedValue(new Error('unreachable'));
    await expect(routes.fetchComputerRoute(ctx, vi.fn(), request)).rejects.toThrow('did not answer at any verified address');
    // Node reports an unhandled rejection before the next task runs.
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(unhandled).toEqual([]);
  } finally {
    process.off('unhandledRejection', handler);
  }
});

const storageSnapshot = () => Object.fromEntries(Array.from({ length: localStorage.length }, (_, i) => {
  const key = localStorage.key(i)!;
  return [key, localStorage.getItem(key)];
}));
const lanRoute = (n: number) => ({ endpoint: `https://192.168.1.${n}:8443`, certFingerprint: `sha256:${String(n % 10).repeat(64)}` });

it('records every probe outcome category in memory only and never changes the pairing on Check now', async () => {
  const { ComputerRouteCheckError } = await import('./computerRoute');
  const routes = await import('./computerRoutes');
  const ctx = context();
  const [other, gateway, changed, refused] = [lanRoute(5), lanRoute(6), lanRoute(7), lanRoute(8)];
  await routes.learnComputerRoutes(ctx, [other, gateway, changed, refused]);
  localStorage.setItem('agent-overflow:session:gpu', '{"credential":"keep"}');
  const before = storageSnapshot();
  expect(routes.computerRoutesSnapshot(ctx).map((route) => [route.endpoint, route.outcome, route.inUse ?? false, route.original ?? false])).toEqual([
    [primary.endpoint, undefined, true, true],
    [other.endpoint, undefined, false, false],
    [gateway.endpoint, undefined, false, false],
    [changed.endpoint, undefined, false, false],
    [refused.endpoint, undefined, false, false],
  ]);
  mocks.probe.mockImplementation(async (route: { endpoint: string }) => {
    if (route.endpoint === other.endpoint) throw new ComputerRouteCheckError('different-computer', 'This address belongs to a different computer.');
    if (route.endpoint === gateway.endpoint) throw new ComputerRouteCheckError('http-status', 'Computer health answered HTTP 502.', 'HTTP 502');
    // The native bridge's own sentences (NetworkPlugin.failureMessage), as a Capacitor rejection.
    if (route.endpoint === changed.endpoint) throw { message: 'The computer\'s certificate could not be verified. Pair it again to verify its identity.' };
    if (route.endpoint === refused.endpoint) throw new Error('The computer could not be reached');
  });
  const checked = await routes.checkComputerRoutes(ctx);
  expect(checked.map((route) => [route.endpoint, route.outcome, route.detail])).toEqual([
    [primary.endpoint, 'ok', undefined],
    [other.endpoint, 'different-computer', undefined],
    [gateway.endpoint, 'http-status', 'HTTP 502'],
    [changed.endpoint, 'pin-mismatch', undefined],
    [refused.endpoint, 'unreachable', 'The computer could not be reached'],
  ]);
  expect(checked.every((route) => typeof route.checkedAtMs === 'number')).toBe(true);
  expect(checked.map((route) => route.kind)).toEqual(['address', 'lan', 'lan', 'lan', 'lan']);
  // Nothing beyond the saved profile: storage, the session's credential and
  // the route in use are as they were.
  expect(storageSnapshot()).toEqual(before);
  expect(checked.find((route) => route.inUse)?.endpoint).toBe(primary.endpoint);
  expect(routes.computerRoutesSnapshot(ctx)).toEqual(checked);
  expect(mocks.pinned).not.toHaveBeenCalled();

  // The record lives with this page's state: a new state starts unchecked.
  routes.forgetComputerRoutes('gpu');
  expect(routes.computerRoutesSnapshot(ctx).every((route) => route.outcome === undefined)).toBe(true);
});

it('records a check its deadline ended as timed out', async () => {
  vi.useFakeTimers();
  const routes = await import('./computerRoutes');
  const ctx = context();
  await routes.learnComputerRoutes(ctx, [publicRoute]);
  mocks.probe.mockImplementation((route: { endpoint: string }, _id, signal: AbortSignal) => route.endpoint === publicRoute.endpoint
    ? new Promise<void>((_resolve, reject) => signal.addEventListener('abort', () => reject(signal.reason), { once: true }))
    : Promise.resolve());
  const checked = routes.checkComputerRoutes(ctx);
  await vi.advanceTimersByTimeAsync(20_100);
  expect((await checked).map((route) => route.outcome)).toEqual(['ok', 'timeout']);
});

it('records the outcomes a selection race finished, not the ones it cancelled', async () => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  await routes.learnComputerRoutes(ctx, [alternate, publicRoute]);
  mocks.probe.mockImplementation(async (route: { endpoint: string }) => {
    if (route.endpoint !== primary.endpoint) throw new Error('The computer could not be reached');
  });
  await routes.checkComputerRoutes(ctx);
  // The primary just failed; the alternative now answers and wins, and the
  // public route is still hanging when the race ends.
  routes.failComputerRoute(ctx, primary.endpoint);
  mocks.probe.mockImplementation((route: { endpoint: string }, _id, signal: AbortSignal) => {
    if (route.endpoint === primary.endpoint) return Promise.reject(new Error('The computer did not respond in time'));
    if (route.endpoint === alternate.endpoint) return Promise.resolve();
    return new Promise<void>((_resolve, reject) => signal.addEventListener('abort', () => reject(signal.reason), { once: true }));
  });
  await routes.fetchComputerRoute(ctx, vi.fn(), request);
  const after = routes.computerRoutesSnapshot(ctx);
  expect(after.map((route) => [route.endpoint, route.outcome, route.inUse ?? false])).toEqual([
    [primary.endpoint, 'timeout', false],
    [alternate.endpoint, 'ok', true],
    // Cancelled by the race: still what the last finished check found.
    [publicRoute.endpoint, 'unreachable', false],
  ]);
});

it('drops an outcome checked under a certificate the computer replaced', async () => {
  const routes = await import('./computerRoutes');
  const ctx = context();
  await routes.learnComputerRoutes(ctx, [alternate]);
  mocks.probe.mockRejectedValue(new Error('The computer could not be reached'));
  await routes.checkComputerRoutes(ctx);
  expect(routes.computerRoutesSnapshot(ctx)[1].outcome).toBe('unreachable');
  await routes.learnComputerRoutes(ctx, [{ ...alternate, certFingerprint: `sha256:${'c'.repeat(64)}` }]);
  expect(routes.computerRoutesSnapshot(ctx)[1]).toEqual({ endpoint: alternate.endpoint, kind: 'lan' });
  // Pruned, not merely unread: trust moving back does not revive a check
  // made before it was replaced.
  await routes.learnComputerRoutes(ctx, [alternate]);
  expect(routes.computerRoutesSnapshot(ctx)[1]).toEqual({ endpoint: alternate.endpoint, kind: 'lan' });
});

it('refuses Check now on an older APK and a snapshot of a changed pairing', async () => {
  const routes = await import('./computerRoutes');
  mocks.supported.mockResolvedValue(false);
  await expect(routes.checkComputerRoutes(context())).rejects.toThrow('latest Android APK');
  expect(mocks.probe).not.toHaveBeenCalled();
  expect(() => routes.computerRoutesSnapshot({ ...context(), current: () => false })).toThrow('pairing changed');
});

// A held selection state takes over the socket path (computerSocketRoute).
// Reading the details of a computer this page reaches without route
// selection must leave that path as it was.
it('reads a snapshot without taking over the socket path of a computer without route selection', async () => {
  const routes = await import('./computerRoutes');
  mocks.supported.mockResolvedValue(false);
  const ctx = context();
  expect(routes.computerRoutesSnapshot(ctx)).toEqual([{ endpoint: primary.endpoint, kind: 'address', original: true, inUse: true }]);
  expect(routes.computerSocketRoute(ctx, 'wss://original.test/ws?t=one-use')).toBeNull();
  await expect(routes.checkComputerRoutes(ctx)).rejects.toThrow('latest Android APK');
  expect(routes.computerSocketRoute(ctx, 'wss://original.test/ws?t=one-use')).toBeNull();

  // A plain-HTTP pairing is refused before any state is held, whatever the APK.
  mocks.supported.mockResolvedValue(true);
  const plain = { ...context(), backend: 'plain', primary: { endpoint: 'http://192.168.1.4:7777' } };
  expect(routes.computerRoutesSnapshot(plain)).toEqual([{ endpoint: 'http://192.168.1.4:7777', kind: 'lan', original: true, inUse: true }]);
  await expect(routes.checkComputerRoutes(plain)).rejects.toThrow('without HTTPS');
  expect(mocks.probe).not.toHaveBeenCalled();
  expect(routes.computerSocketRoute(plain, 'wss://192.168.1.4:7777/ws')).toBeNull();
});
