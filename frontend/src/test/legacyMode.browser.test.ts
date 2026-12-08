// The app's bundle turns Svelte's legacy mode on as it loads, and every
// test file runs in it from its first line (setup.browser.ts), whether or not it
// loads a component that uses no rune. This file loads none.
import { flushSync } from 'svelte';
import { expect, it } from 'vitest';
import { selfWritingRoot } from './fixtures/selfWritingRoot.svelte';

it("runs effects outside a component by the app's legacy rules", () => {
  const root = selfWritingRoot();
  try {
    flushSync();
    expect(root.runs()).toBe(1);
  } finally {
    root.dispose();
  }
});
