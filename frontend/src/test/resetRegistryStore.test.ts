import { describe, expect, it, vi } from 'vitest';
import { collectGarbage } from './helpers/gc';
import { resetRegistry } from './resetRegistry';
import * as held from './fixtures/resetStoreModule';

// A module's createStore() binding is reset after every test, in every
// instance a file loaded, though the module exports no reset and nothing
// it exports references the store. An instance nothing references is
// still dropped once it is collected.
type Module = typeof import('./fixtures/resetStoreModule');
let older: Module | undefined;
let newer: Module;

describe('a store module across tests', { shuffle: false }, () => {
  // The tests run in order, never shuffled: each reads what the one before it left.
  it('a test changes the store of the module and of two more instances', async () => {
    vi.resetModules();
    older = await import('./fixtures/resetStoreModule');
    vi.resetModules();
    newer = await import('./fixtures/resetStoreModule');
    expect(new Set([held, older, newer]).size).toBe(3);
    expect(resetRegistry.keys()).toContain('src/test/fixtures/resetStoreModule.ts');
    for (const instance of [held, older, newer]) instance.bump();
    // Collect before the reset runs: the registration must survive while the
    // module's exports do.
    for (let round = 0; round < 3; round += 1) await collectGarbage();
  });

  it('resets every instance after the test, with no reset export', () => {
    for (const instance of [held, older!, newer]) {
      expect(instance.getCount()).toBe(0);
      instance.bump();
    }
  });

  it('resets every instance a test still holds after every later test', () => {
    for (const instance of [held, older!, newer]) expect(instance.getCount()).toBe(0);
  });

  it('does not keep an instance nothing references', async () => {
    const probe = new WeakRef(older!.getCount);
    older = undefined;
    for (let round = 0; round < 20 && probe.deref() !== undefined; round += 1) await collectGarbage();
    expect(probe.deref()).toBeUndefined();
  });

  it('resets only the named modules mid-test, and fails a name not loaded', async () => {
    held.bump();
    const absent = 'src/test/fixtures/notLoaded.ts';
    expect((await resetRegistry.resetModules([absent])).map(String)).toEqual([`Error: ${absent} is not loaded: nothing to reset`]);
    expect(held.getCount()).toBe(1);
    expect(await resetRegistry.resetModules(['src/test/fixtures/resetStoreModule.ts'])).toEqual([]);
    expect(held.getCount()).toBe(0);
  });
});
