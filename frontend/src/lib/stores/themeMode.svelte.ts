// THE resolver for the active light/dark mode: the appearance selection's
// `mode` plus the system color-scheme preference for `'system'`. Exposes a
// pure read so consumers can call it from `$derived` blocks without
// triggering Svelte 5's `state_unsafe_mutation` guard.
//
// The mode moved OUT of `settings.theme` and into
// `<configDir>/themes/appearance.json` (docs/architecture/theme-system.md §6.2):
// theme is a property of the CLIENT MACHINE, not of a backend, and a client
// will eventually be able to attach to more than one backend at a time. This
// module's public surface did not move with it — every consumer still calls
// `getResolvedTheme()`, and this file still owns the app's one `matchMedia`
// subscription.
//
// This module owns the app's ONLY `matchMedia(prefers-color-scheme)`
// subscription. `utils/theme.ts` used to carry a second, independent one
// for the html class stamp, so an OS flip travelled two unrelated paths
// with no ordering relationship between them; that file is now a pure
// applier fed from here (App.svelte: an `$effect.pre` calling
// `applyThemeClass(getResolvedTheme())`, so the stamp lands before any
// descendant user effect reads the cascade), alongside the xterm and
// mermaid consumers. Do not add another listener —
// read this instead.
//
// The listener is attached lazily on first `'system'` read and survives
// until `teardownThemeModeForTest()` is called. In practice that first read
// is App.svelte's theme effect at mount (default `mode: 'system'`), i.e.
// boot, a few ticks after `detectSystemModeOnce()` seeded the cache.

import { getAppearanceMode } from './appearance.svelte';
import type { ResolvedTheme } from '../utils/theme';
import { ignoreThrow } from '../utils/ignoreFailure';
import { createStore } from '../utils/store.svelte';

// Defined in `utils/theme.ts` (a pure util must not import from `stores/`)
// and re-exported here, which is where consumers already reach for it.
export type { ResolvedTheme };

const store = createStore();
// Written on the first read, which can be inside a $derived, so not reactive.
const subscribed = store.value(() => false);
const systemMode = store.state<ResolvedTheme>(() => detectSystemModeOnce());

function detectSystemModeOnce(): ResolvedTheme {
  if (typeof window === 'undefined') return 'dark';
  try {
    return window.matchMedia('(prefers-color-scheme: dark)').matches
      ? 'dark'
      : 'light';
  } catch {
    return 'dark';
  }
}

function ensureSystemSubscription(): void {
  if (subscribed.current) return;
  if (typeof window === 'undefined') return;
  ignoreThrow(() => {
    const query = window.matchMedia('(prefers-color-scheme: dark)');
    store.lifetime.listen(query, 'change', (e) => {
      systemMode.current = e.matches ? 'dark' : 'light';
    });
    subscribed.current = true;
  }, 'best-effort');
}

/**
 * Returns the resolved light/dark mode for the current appearance selection.
 * `'system'` reads `prefers-color-scheme` and re-evaluates when the
 * media query fires (subscriber attached lazily on first read).
 *
 * **Pure read** — safe to call from `$derived` blocks.
 */
export function getResolvedTheme(): ResolvedTheme {
  // `getAppearanceMode()`, not `getAppearance().mode`: this resolver is read
  // by every palette consumer in the app, and reading the whole selection box
  // here made the applier's `windowBackground` cache write wake all of them
  // for a re-resolve that settled identical. The mode has a box of its own.
  const setting = getAppearanceMode();
  if (setting === 'light') return 'light';
  if (setting === 'dark') return 'dark';
  // 'system' or unset
  ensureSystemSubscription();
  return systemMode.current;
}

/** Used in tests to verify the listener is removed cleanly. */
export function teardownThemeModeForTest(): void {
  store.reset();
}
