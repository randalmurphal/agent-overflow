// Live-socket tray retractions on the native phone shell.
//
// Background alerts arrive exclusively through E2EE push; the live socket
// handles only retractions so handled alerts clear immediately from the tray
// without competing as a second alert producer.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const seam = vi.hoisted(() => ({
  native: true,
  bridge: null as unknown,
  subscriptions: [] as {
    name: string;
    handler: (data: unknown, origin: { backendId: string }) => void;
  }[],
  cancels: 0,
}));

vi.mock('../native/plugins', () => ({
  pushPlugin: async () => seam.bridge,
}));

vi.mock('./wailsEvents', () => ({
  wailsEventOn: (
    name: string,
    handler: (data: unknown, origin: { backendId: string }) => void,
  ) => {
    seam.subscriptions.push({ name, handler });
    return () => {
      seam.cancels += 1;
    };
  },
}));

import { startPushPresenter, stopPushPresenter } from './pushPresenter.svelte';
import { notificationTag } from '../notifications/tag';

interface FakeTray {
  retracted: { id: string; rev?: number }[];
  retract(options: { id: string; rev?: number }): Promise<void>;
}

function fakeTray(): FakeTray {
  const tray: FakeTray = {
    retracted: [],
    async retract(options) {
      tray.retracted.push(options);
    },
  };
  return tray;
}

let tray: FakeTray;

async function deliver(send: unknown, backendId = 'home-9'): Promise<void> {
  for (const sub of seam.subscriptions) sub.handler(send, { backendId });
  await Promise.resolve();
  await Promise.resolve();
}

beforeEach(() => {
  tray = fakeTray();
  seam.native = true;
  seam.bridge = tray;
  seam.subscriptions = [];
  seam.cancels = 0;
  vi.spyOn(console, 'warn').mockImplementation(() => {});
});

afterEach(() => {
  stopPushPresenter();
  vi.restoreAllMocks();
});

describe('startPushPresenter', () => {
  it('ignores non-retraction socket frames because push is the sole alert producer', async () => {
    await startPushPresenter();
    await deliver({
      id: 'thread:t-1',
      kind: 'turn-complete',
      title: 'Fix the parser',
      body: 'Completed',
      target: { kind: 'thread', threadId: 't-1' },
    });
    expect(tray.retracted).toEqual([]);
  });

  it('retracts by <backendId>|<id> tag and forwards monotonic rev, keeping machines separate', async () => {
    await startPushPresenter();
    await deliver({ id: 'thread:t-1', retract: true, rev: 12 }, 'home-9');
    await deliver({ id: 'thread:t-1', retract: true, rev: 4 }, 'laptop');
    await deliver({ id: 'thread:t-1', retract: true }, '');
    expect(tray.retracted).toEqual([
      { id: 'home-9|thread:t-1', rev: 12 },
      { id: 'laptop|thread:t-1', rev: 4 },
      { id: 'thread:t-1' },
    ]);
  });

  it('ignores retractions with no id', async () => {
    await startPushPresenter();
    await deliver({ retract: true });
    await deliver({ id: 7, retract: true });
    expect(tray.retracted).toEqual([]);
  });

  it('subscribes nothing off a shell or when plugin is absent', async () => {
    seam.native = false;
    await startPushPresenter();
    expect(seam.subscriptions).toHaveLength(0);

    seam.native = true;
    seam.bridge = null;
    await startPushPresenter();
    expect(seam.subscriptions).toHaveLength(0);
  });

  it('subscribes once and drops cleanly when stopped', async () => {
    await startPushPresenter();
    await startPushPresenter();
    expect(seam.subscriptions).toHaveLength(1);
    stopPushPresenter();
    expect(seam.cancels).toBe(1);
  });
});

describe('notificationTag', () => {
  it('is <backend>|<id>, or bare id when origin is empty', () => {
    expect(notificationTag('thread:t-1', 'home-9')).toBe('home-9|thread:t-1');
    expect(notificationTag('thread:t-1', '')).toBe('thread:t-1');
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
