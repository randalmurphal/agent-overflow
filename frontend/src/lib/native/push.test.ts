import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const seam = vi.hoisted(() => ({
  native: true,
  bridge: null as unknown,
  pinned: null as string | null,
  backends: [] as { id: string; home: boolean; name: string }[],
  backendListeners: new Set<() => void>(),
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

vi.mock('./plugins', () => ({
  pushPlugin: async () => seam.bridge,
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
  pendingTap: { id?: string; target?: string } | Error;
  prompts: number;
  revokedBackends: string[];
  listeners: { tap: ((tap: unknown) => void)[]; enrollmentChanged: (() => void)[] };
  removals: number;
  requestPermission(): Promise<{ granted: boolean }>;
  ensureEnrolled(): Promise<{ configured: boolean; enrolled: boolean }>;
  provisionGrant(options: { backendId: string }): Promise<{
    platform: string;
    grantId: string;
    sendSecret: string;
    encKey: string;
  }>;
  revokeGrant(options: { backendId: string }): Promise<void>;
  retract(options: { id: string }): Promise<void>;
  takePendingTap(): Promise<{ id?: string; target?: string }>;
  addListener(event: string, handler: (value: never) => void): Promise<{ remove: () => Promise<void> }>;
}

function fakeBridge(): FakeBridge {
  const bridge: FakeBridge = {
    permission: { granted: true },
    enrollment: { configured: true, enrolled: true },
    pendingTap: {},
    prompts: 0,
    revokedBackends: [],
    listeners: { tap: [], enrollmentChanged: [] },
    removals: 0,
    async requestPermission() {
      bridge.prompts += 1;
      if (bridge.permission instanceof Error) throw bridge.permission;
      return bridge.permission;
    },
    async ensureEnrolled() {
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
    { id: '', home: true, name: 'desk' },
    { id: 'laptop', home: false, name: 'laptop' },
  ];
  seam.backendListeners.clear();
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
  it('provisions a distinct grant and E2EE key for every attached backend', async () => {
    await startPushRegistration();
    expect(seam.registered).toEqual([
      { backend: '', platform: 'android', grantId: 'grant-home', sendSecret: 'sec-home', encKey: 'key-home' },
      { backend: 'laptop', platform: 'android', grantId: 'grant-laptop', sendSecret: 'sec-laptop', encKey: 'key-laptop' },
    ]);
    expect(__pushEnrolledForTest()).toBe(true);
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
    seam.backends = [...seam.backends, { id: 'server', home: false, name: 'server' }];
    for (const listener of seam.backendListeners) listener();
    await vi.waitFor(() => expect(seam.registered).toHaveLength(3));
    expect(seam.registered.map((row) => row.grantId)).toEqual(['grant-home', 'grant-laptop', 'grant-server']);

    seam.registered = [];
    for (const listener of bridge.listeners.enrollmentChanged) listener();
    await vi.waitFor(() => expect(seam.registered).toHaveLength(3));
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
  });
});

describe('unregisterPushFrom', () => {
  it('revokes natively (relay + local key) and calls UnregisterPushGrant on the backend', async () => {
    await startPushRegistration();
    await unregisterPushFrom('laptop');
    expect(bridge.revokedBackends).toEqual(['laptop']);
    expect(seam.unregistered).toEqual(['laptop']);
  });

  it('still revokes natively even when the backend is unreachable', async () => {
    seam.unreachable.add('laptop');
    await expect(unregisterPushFrom('laptop')).resolves.toBeUndefined();
    expect(bridge.revokedBackends).toEqual(['laptop']);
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
