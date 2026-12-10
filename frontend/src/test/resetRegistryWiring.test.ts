import { expect, it } from 'vitest';
import { resetRegistry } from './resetRegistry';
import * as wired from './fixtures/wiredModule';

// A module's `wire…` export installs its wiring as the module loads and
// again at the end of every reset, which releases it first.

// The tests run in order: each reads what the one before it left.
it('is installed as the module loads', () => {
  expect(wired.registered()).toEqual(['wired']);
  wired.wireFixture()();
  expect(wired.registered()).toEqual([]);
});

it('is installed again by the reset after the test that released it', () => {
  expect(wired.registered()).toEqual(['wired']);
});

it('is installed again after a mid-test reset of the module', async () => {
  expect(await resetRegistry.resetModules(['src/test/fixtures/wiredModule.ts'])).toEqual([]);
  expect(wired.registered()).toEqual(['wired']);
});

it('is installed afresh after a mid-test reset of the module it registers into alone', async () => {
  expect(await resetRegistry.resetModules(['src/test/fixtures/wiringHub.ts'])).toEqual([]);
  expect(wired.registered()).toEqual(['wired']);
});

it('is released and installed afresh by a full reset', async () => {
  const before = wired.wireFixture();
  expect(await resetRegistry.reset()).toEqual([]);
  expect(wired.registered()).toEqual(['wired']);
  // A fresh install: the release taken before the reset is spent.
  expect(wired.wireFixture()).not.toBe(before);
  before();
  expect(wired.registered()).toEqual(['wired']);
});
