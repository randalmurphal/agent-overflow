import { describe, expect, it } from 'vitest';
import { resetRegistry } from './resetRegistry';
import * as wired from './fixtures/wiredModule';
import { joinHub } from './fixtures/wiringHub';

// A module's `wire…` export installs its wiring as the module loads and
// again at the end of every reset between tests, which releases it first.
// A mid-test restart of some modules keeps every wiring and every
// registration other modules made into them.
const WIRED = 'src/test/fixtures/wiredModule.ts';
const HUB = 'src/test/fixtures/wiringHub.ts';

describe('wiring across resets', { shuffle: false }, () => {
  // The tests run in order, never shuffled: each reads what the one before it left.
  it('is installed as the module loads', () => {
    expect(wired.registered()).toEqual(['wired']);
    wired.wireFixture()();
    expect(wired.registered()).toEqual([]);
  });

  it('is installed again by the reset after the test that released it', () => {
    expect(wired.registered()).toEqual(['wired']);
  });

  it('stays installed, as the same installation, through a mid-test restart of its module', async () => {
    const release = wired.wireFixture();
    expect(await resetRegistry.resetModules([WIRED])).toEqual([]);
    expect(wired.registered()).toEqual(['wired']);
    expect(wired.wireFixture()).toBe(release);
  });

  it('keeps every registration, wired or made at run time, through a mid-test restart of the module it registers into', async () => {
    joinHub('runtime');
    expect(await resetRegistry.resetModules([HUB])).toEqual([]);
    expect(wired.registered()).toEqual(['wired', 'runtime']);
  });

  it('leaves only the wiring after the reset between tests, which clears a registration a test made', () => {
    expect(wired.registered()).toEqual(['wired']);
  });

  it('is released and installed afresh by a full reset', async () => {
    const before = wired.wireFixture();
    joinHub('runtime');
    expect(await resetRegistry.reset()).toEqual([]);
    expect(wired.registered()).toEqual(['wired']);
    // A fresh install: the release taken before the reset is spent.
    expect(wired.wireFixture()).not.toBe(before);
    before();
    expect(wired.registered()).toEqual(['wired']);
  });
});
