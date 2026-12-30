import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

interface FakeBackendEntry {
  id: string;
  home: boolean;
  name: string;
  backendId?: string;
  status?: { status: string };
  client?: {
    onStatusChange: (cb: (snap: { status: string }) => void) => () => void;
    emitStatus: (status: string) => void;
  };
}

function makeBackendEntry(id: string, home: boolean, name: string, backendId = ''): FakeBackendEntry {
  const statusHandlers = new Set<(snap: { status: string }) => void>();
  const entry: FakeBackendEntry = {
    id,
    home,
    name,
    backendId,
    status: { status: 'connected' },
    client: {
      onStatusChange(cb) {
        statusHandlers.add(cb);
        return () => statusHandlers.delete(cb);
      },
      emitStatus(next) {
        entry.status = { status: next };
        for (const cb of statusHandlers) cb({ status: next });
      },
    },
  };
  return entry;
}

const seam = vi.hoisted(() => ({
  native: true,
  bridge: null as unknown,
  pinned: null as string | null,
  backends: [] as FakeBackendEntry[],
  identities: new Map<string, { backendId: string }>(),
  backendListeners: new Set<() => void>(),
  identityListeners: new Set<(identity: { backendId: string }, backendKey: string) => void>(),
  registered: [] as {
    backend: string | null;
    platform: string;
    grantId: string;
    sendSecret: string;
    encKey: string;
  }[],
  unregistered: [] as (string | null)[],
  unreachable: new Set<string>(),
}));

vi.mock('./plugins', async () => {
  const actual = await vi.importActual<typeof import('./plugins')>('./plugins');
  return {
    pushPlugin: async () => seam.bridge,
    pushCapabilities: actual.pushCapabilities,
  };
});

vi.mock('../transport/backendIdentity', () => ({
  getBackendIdentity: (key: string) => seam.identities.get(key) ?? null,
  onBackendIdentity: (listener: (identity: { backendId: string }, backendKey: string) => void) => {
    seam.identityListeners.add(listener);
    // Match real backendIdentity.ts: fire synchronously for every known entry!
    for (const [key, identity] of seam.identities) {
      listener(identity, key);
    }
    return () => seam.identityListeners.delete(listener);
  },
}));

vi.mock('../stores/bindings', () => ({
  RegisterPushGrant: async (
    platform: string,
    grantId: string,
    sendSecret: string,
    encKey: string,
  ) => {
    const backend = seam.pinned;
    if (backend !== null && seam.unreachable.has(backend)) throw new Error('unreachable');
    seam.registered.push({ backend, platform, grantId, sendSecret, encKey });
  },
  UnregisterPushGrant: async () => {
    const backend = seam.pinned;
    if (backend !== null && seam.unreachable.has(backend)) throw new Error('unreachable');
    seam.unregistered.push(backend);
  },
}));

vi.mock('../transport/backends', () => ({
  attachedBackends: () => seam.backends,
  backendById: (key: string) => seam.backends.find((entry) => entry.id === key),
  onBackendsChanged: (listener: () => void) => {
    seam.backendListeners.add(listener);
    return () => seam.backendListeners.delete(listener);
  },
  withBackendTarget: <T>(backendId: string, issue: () => T): T => {
    seam.pinned = backendId;
    try {
      return issue();
    } finally {
      seam.pinned = null;
    }
  },
}));

import {
  __pushEnrolledForTest,
  startPushRegistration,
  stopPushRegistration,
  unregisterPushFrom,
  watchPushTaps,
} from './push';

interface FakeBridge {
  permission: { granted: boolean } | Error;
  enrollment: { configured: boolean; enrolled: boolean } | Error;
  caps: { relayPush: boolean; notificationSettings: boolean; revisionRetract: boolean } | Error;
  pendingTap: { id?: string; target?: string } | Error;
  prompts: number;
  enrollCalls: number;
  confirmedGrants: { backendId: string; grantId: string }[];
  revokedBackends: string[];
  listeners: { tap: ((tap: unknown) => void)[]; enrollmentChanged: (() => void)[] };
  removals: number;
  capabilities(): Promise<{ relayPush: boolean; notificationSettings: boolean; revisionRetract: boolean }>;
  requestPermission(): Promise<{ granted: boolean }>;
  ensureEnrolled(): Promise<{ configured: boolean; enrolled: boolean }>;
  provisionGrant(options: { backendId: string }): Promise<{
    platform: string;
    grantId: string;
    sendSecret: string;
    encKey: string;
  }>;
  confirmGrantRegistered(options: { backendId: string; grantId: string }): Promise<void>;
  revokeGrant(options: { backendId: string }): Promise<void>;
  retract(options: { id: string; rev?: number }): Promise<void>;
  takePendingTap(): Promise<{ id?: string; target?: string }>;
  addListener(event: string, handler: (value: never) => void): Promise<{ remove: () => Promise<void> }>;
}

function fakeBridge(): FakeBridge {
  const bridge: FakeBridge = {
    permission: { granted: true },
    enrollment: { configured: true, enrolled: true },
    caps: { relayPush: true, notificationSettings: true, revisionRetract: true },
    pendingTap: {},
    prompts: 0,
    enrollCalls: 0,
    confirmedGrants: [],
    revokedBackends: [],
    listeners: { tap: [], enrollmentChanged: [] },
    removals: 0,
    async capabilities() {
      if (bridge.caps instanceof Error) throw bridge.caps;
      return bridge.caps;
    },
    async requestPermission() {
      bridge.prompts += 1;
      if (bridge.permission instanceof Error) throw bridge.permission;
      return bridge.permission;
    },
    async ensureEnrolled() {
      bridge.enrollCalls += 1;
      if (bridge.enrollment instanceof Error) throw bridge.enrollment;
      return bridge.enrollment;
    },
    async provisionGrant({ backendId }) {
      const label = backendId || 'home';
      return {
        platform: 'android',
        grantId: `grant-${label}`,
        sendSecret: `sec-${label}`,
        encKey: `key-${label}`,
      };
    },
    async confirmGrantRegistered(opts) {
      bridge.confirmedGrants.push(opts);
    },
    async revokeGrant({ backendId }) {
      bridge.revokedBackends.push(backendId);
    },
    async retract() {},
    async takePendingTap() {
      if (bridge.pendingTap instanceof Error) throw bridge.pendingTap;
      return bridge.pendingTap;
    },
    async addListener(event: string, handler: (value: never) => void) {
      if (event === 'tap') {
        bridge.listeners.tap.push(handler as (value: unknown) => void);
        return {
          remove: async () => {
            bridge.removals += 1;
            const at = bridge.listeners.tap.indexOf(handler as (value: unknown) => void);
            if (at !== -1) bridge.listeners.tap.splice(at, 1);
          },
        };
      }
      const fn = handler as unknown as () => void;
      bridge.listeners.enrollmentChanged.push(fn);
      return {
        remove: async () => {
          bridge.removals += 1;
          const at = bridge.listeners.enrollmentChanged.indexOf(fn);
          if (at !== -1) bridge.listeners.enrollmentChanged.splice(at, 1);
        },
      };
    },
  };
  return bridge;
}

let bridge: FakeBridge;

beforeEach(() => {
  bridge = fakeBridge();
  seam.native = true;
  seam.bridge = bridge;
  seam.pinned = null;
  seam.backends = [
    makeBackendEntry('', true, 'desk', 'uuid-home'),
    makeBackendEntry('laptop', false, 'laptop', 'uuid-laptop'),
  ];
  seam.identities.clear();
  seam.identities.set('', { backendId: 'uuid-home' });
  seam.identities.set('laptop', { backendId: 'uuid-laptop' });
  seam.backendListeners.clear();
  seam.identityListeners.clear();
  seam.registered = [];
  seam.unregistered = [];
  seam.unreachable.clear();
  vi.spyOn(console, 'warn').mockImplementation(() => {});
  vi.spyOn(console, 'info').mockImplementation(() => {});
});

afterEach(() => {
  stopPushRegistration();
  vi.restoreAllMocks();
});

describe('startPushRegistration', () => {
  it('provisions a distinct grant and E2EE key keyed by real backend UUID and calls ensureEnrolled once', async () => {
    await startPushRegistration();
    expect(bridge.enrollCalls).toBe(1);
    expect(seam.registered).toEqual([
      { backend: '', platform: 'android', grantId: 'grant-uuid-home', sendSecret: 'sec-uuid-home', encKey: 'key-uuid-home' },
      { backend: 'laptop', platform: 'android', grantId: 'grant-uuid-laptop', sendSecret: 'sec-uuid-laptop', encKey: 'key-uuid-laptop' },
    ]);
    expect(bridge.confirmedGrants).toEqual([
      { backendId: 'uuid-home', grantId: 'grant-uuid-home' },
      { backendId: 'uuid-laptop', grantId: 'grant-uuid-laptop' },
    ]);
    expect(__pushEnrolledForTest()).toBe(true);
  });

  it('degrades cleanly on older APKs that do not implement Push.capabilities()', async () => {
    bridge.caps = new Error('Push.capabilities() is not implemented on android');
    await startPushRegistration();
    expect(bridge.prompts).toBe(0);
    expect(bridge.enrollCalls).toBe(0);
    expect(seam.registered).toEqual([]);
  });

  it('defers provisioning for HOME until a non-empty backend UUID is known and retries on reconnect', async () => {
    seam.backends = [makeBackendEntry('', true, 'desk', '')];
    seam.identities.clear();
    seam.identities.set('', { backendId: '' });
    await startPushRegistration();
    expect(seam.registered).toEqual([]);

    // Once bootstrap delivers the UUID, HOME registers cleanly.
    seam.identities.set('', { backendId: 'uuid-home' });
    seam.unreachable.add('');
    for (const listener of seam.identityListeners) listener({ backendId: 'uuid-home' }, '');
    await Promise.resolve();
    expect(seam.registered).toEqual([]);

    // Unchanged reconnect (no new identity event) retries the failed registration!
    seam.unreachable.delete('');
    seam.backends[0].client!.emitStatus('reconnecting');
    seam.backends[0].client!.emitStatus('connected');
    await vi.waitFor(() => expect(seam.registered).toHaveLength(1));
    expect(seam.registered[0].grantId).toBe('grant-uuid-home');
  });

  it('fences detach racing await provisionGrant and revokes instead of registering', async () => {
    let releaseProvision!: () => void;
    const origProvision = bridge.provisionGrant.bind(bridge);
    bridge.provisionGrant = async (opts) => {
      if (opts.backendId === 'uuid-laptop') {
        await new Promise<void>((resolve) => { releaseProvision = resolve; });
      }
      return origProvision(opts);
    };
    const startDone = startPushRegistration();
    await vi.waitFor(() => expect(releaseProvision).toBeDefined());

    // Detach laptop while provisionGrant is still awaiting.
    seam.backends = seam.backends.filter((b) => b.id !== 'laptop');
    await unregisterPushFrom('laptop');
    releaseProvision();
    await startDone;

    expect(seam.registered.map((r) => r.backend)).toEqual(['']);
    expect(bridge.revokedBackends).toContain('uuid-laptop');
  });

  it('does nothing off a shell or when plugin is absent', async () => {
    seam.native = false;
    seam.bridge = null;
    await startPushRegistration();
    expect(seam.registered).toEqual([]);
    expect(bridge.prompts).toBe(0);

    seam.native = true;
    await startPushRegistration();
    expect(seam.registered).toEqual([]);
  });

  it('asks for permission once per boot after a refusal', async () => {
    bridge.permission = { granted: false };
    await startPushRegistration();
    await startPushRegistration();
    expect(bridge.prompts).toBe(1);
    expect(seam.registered).toEqual([]);
  });

  it('treats a build with no push configuration as a normal outcome', async () => {
    bridge.enrollment = { configured: false, enrolled: false };
    await startPushRegistration();
    expect(seam.registered).toEqual([]);
    expect(console.info).toHaveBeenCalledTimes(1);
    expect(console.warn).not.toHaveBeenCalled();
  });

  it('provisions a grant for a backend attached after boot and on enrollmentChanged', async () => {
    await startPushRegistration();
    seam.registered = [];
    seam.backends = [...seam.backends, makeBackendEntry('server', false, 'server', 'uuid-server')];
    seam.identities.set('server', { backendId: 'uuid-server' });
    for (const listener of seam.backendListeners) listener();
    await vi.waitFor(() => expect(seam.registered).toHaveLength(3));
    expect(seam.registered.map((row) => row.grantId)).toEqual(['grant-uuid-home', 'grant-uuid-laptop', 'grant-uuid-server']);

    seam.registered = [];
    for (const listener of bridge.listeners.enrollmentChanged) listener();
    await vi.waitFor(() => expect(seam.registered).toHaveLength(3));

    // Re-pairing or reconnecting publishes identity on a new session -> re-registers that backend.
    seam.registered = [];
    for (const listener of seam.identityListeners) listener({ backendId: 'uuid-server' }, 'server');
    await vi.waitFor(() => expect(seam.registered).toHaveLength(1));
    expect(seam.registered[0].grantId).toBe('grant-uuid-server');
  });

  it('retries enrollment when backend identity arrives after offline boot failure', async () => {
    bridge.enrollment = new Error('offline');
    await startPushRegistration();
    expect(__pushEnrolledForTest()).toBe(false);
    expect(seam.registered).toEqual([]);

    bridge.enrollment = { configured: true, enrolled: true };
    for (const listener of seam.identityListeners) listener({ backendId: 'uuid-home' }, '');
    await vi.waitFor(() => expect(seam.registered).toHaveLength(1));
    expect(__pushEnrolledForTest()).toBe(true);
  });

  it('resets enrolled and triggers re-enrollment when provisionGrant reports REENROLL_REQUIRED', async () => {
    let calls = 0;
    const origProvision = bridge.provisionGrant.bind(bridge);
    bridge.provisionGrant = async (opts) => {
      calls += 1;
      if (calls === 1) throw new Error('REENROLL_REQUIRED: relay grant requires re-enrollment: HTTP 404');
      return origProvision(opts);
    };
    await startPushRegistration();
    expect(bridge.enrollCalls).toBeGreaterThanOrEqual(2);
  });

  it('keeps registering other backends when one is unreachable', async () => {
    seam.unreachable.add('');
    await startPushRegistration();
    expect(seam.registered.map((r) => r.backend)).toEqual(['laptop']);
  });

  it('drops subscriptions and resets state when stopped', async () => {
    await startPushRegistration();
    stopPushRegistration();
    expect(__pushEnrolledForTest()).toBe(false);
    expect(bridge.removals).toBe(1);
    expect(seam.backendListeners.size).toBe(0);
    expect(seam.identityListeners.size).toBe(0);
  });
});

describe('unregisterPushFrom', () => {
  it('dispatches UnregisterPushGrant synchronously before awaiting native revoke and revokes by UUID', async () => {
    await startPushRegistration();
    let releaseRevoke!: () => void;
    const revokePending = new Promise<void>((resolve) => {
      releaseRevoke = resolve;
    });
    const origRevoke = bridge.revokeGrant.bind(bridge);
    bridge.revokeGrant = async (opts) => {
      await revokePending;
      return origRevoke(opts);
    };

    const done = unregisterPushFrom('laptop');
    // Before revokeGrant finishes (and before the caller's synchronous socket close),
    // UnregisterPushGrant has already been issued.
    expect(seam.unregistered).toEqual(['laptop']);
    releaseRevoke();
    await done;
    expect(bridge.revokedBackends).toEqual(['uuid-laptop']);
  });

  it('still revokes natively even when the backend is unreachable', async () => {
    seam.unreachable.add('laptop');
    await expect(unregisterPushFrom('laptop')).resolves.toBeUndefined();
    expect(bridge.revokedBackends).toEqual(['uuid-laptop']);
    expect(seam.unregistered).toEqual([]);
  });
});

describe('watchPushTaps', () => {
  it('delivers the cold-start pending tap and subsequent live taps', async () => {
    const seen: unknown[] = [];
    bridge.pendingTap = { id: 'thread:1', target: '{"kind":"thread","threadId":"t-1"}' };
    const stop = await watchPushTaps((target) => seen.push(target));
    await vi.waitFor(() => expect(seen).toHaveLength(1));
    expect(seen[0]).toEqual({ kind: 'thread', threadId: 't-1' });

    for (const handler of bridge.listeners.tap) {
      handler({ id: 'thread:2', target: '{"kind":"thread","threadId":"t-2"}' });
    }
    expect(seen[1]).toEqual({ kind: 'thread', threadId: 't-2' });
    stop();
    expect(bridge.listeners.tap).toHaveLength(0);
  });

  it('ignores taps on legacy APKs that do not advertise authenticated relayPush capability', async () => {
    const seen: unknown[] = [];
    bridge.caps = new Error('Push.capabilities() is not implemented on android');
    bridge.pendingTap = { id: 'thread:1', target: '{"kind":"thread","threadId":"t-1"}' };
    const stop = await watchPushTaps((target) => seen.push(target));
    expect(seen).toEqual([]);
    expect(bridge.listeners.tap).toHaveLength(0);
    stop();
  });
});

let capacitorDescriptor: PropertyDescriptor | undefined;
beforeEach(() => {
  capacitorDescriptor = Object.getOwnPropertyDescriptor(window, 'Capacitor');
  (window as Window & { Capacitor?: { isNativePlatform: () => boolean; getPlatform: () => string } }).Capacitor = {
    isNativePlatform: () => seam.native,
    getPlatform: () => (seam.native ? 'android' : 'web'),
  };
});
afterEach(() => {
  if (capacitorDescriptor) Object.defineProperty(window, 'Capacitor', capacitorDescriptor);
  else delete (window as Window & { Capacitor?: unknown }).Capacitor;
});
