import { beforeEach, afterEach, describe, expect, it, vi } from 'vitest';

const seam = vi.hoisted(() => ({
  native: true,
  available: new Set(['Bundle', 'Push', 'Speech', 'BiometricKey']),
  registerPlugin: vi.fn((name: string) =>
    // Mimic Capacitor's real registerPlugin proxy, which answers `then` with a
    // rejecting function so returning it bare from an async function hangs/fails
    // unless wrapped in `unthenable(...)`.
    new Proxy(
      { __pluginName: name },
      {
        get(target, prop) {
          if (prop === 'then') {
            return () => {
              const rejected = Promise.reject(new Error(`"${name}.then()" is not implemented`));
              rejected.catch(() => {});
              return rejected;
            };
          }
          return Reflect.get(target, prop, target);
        },
      },
    ),
  ),
}));


vi.mock('@capacitor/core', () => ({
  Capacitor: {
    isPluginAvailable: (name: string) => seam.available.has(name),
  },
  registerPlugin: (name: string) => seam.registerPlugin(name),
}));

import { biometricKeyPlugin, bundlePlugin, pushPlugin, speechPlugin } from './plugins';

describe('registered Capacitor plugin caching', () => {
  afterEach(() => {
    seam.native = true;
    seam.available = new Set(['Bundle', 'Push', 'Speech', 'BiometricKey']);
    seam.registerPlugin.mockClear();
  });

  it('registers each custom plugin only once across repeated calls and returns the same unthenable proxy', async () => {
    const bio1 = await biometricKeyPlugin();
    const bio2 = await biometricKeyPlugin();
    expect(bio1).not.toBeNull();
    expect(bio2).toBe(bio1);
    expect((bio1 as unknown as { then?: unknown }).then).toBeUndefined();

    const bundle1 = await bundlePlugin();
    const bundle2 = await bundlePlugin();
    expect(bundle2).toBe(bundle1);

    const push1 = await pushPlugin();
    const push2 = await pushPlugin();
    expect(push2).toBe(push1);

    const speech1 = await speechPlugin();
    const speech2 = await speechPlugin();
    expect(speech2).toBe(speech1);

    expect(seam.registerPlugin).toHaveBeenCalledTimes(4);
    expect(seam.registerPlugin.mock.calls.map(([name]) => name)).toEqual([
      'BiometricKey',
      'Bundle',
      'Push',
      'Speech',
    ]);

    // Off the native shell, accessors still return null even after caching.
    seam.native = false;
    expect(await biometricKeyPlugin()).toBeNull();
    expect(await bundlePlugin()).toBeNull();
    expect(await pushPlugin()).toBeNull();
    expect(await speechPlugin()).toBeNull();
  });
});

let capacitorDescriptor: PropertyDescriptor | undefined;
beforeEach(() => {
  capacitorDescriptor = Object.getOwnPropertyDescriptor(window, 'Capacitor');
  (window as Window & { Capacitor?: { isNativePlatform: () => boolean; getPlatform: () => string } }).Capacitor = {
    isNativePlatform: () => seam.native,
    getPlatform: () => 'web',
  };
});
afterEach(() => {
  if (capacitorDescriptor) Object.defineProperty(window, 'Capacitor', capacitorDescriptor);
  else delete (window as Window & { Capacitor?: unknown }).Capacitor;
});
