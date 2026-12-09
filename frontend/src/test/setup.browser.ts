// Setup for the real-Chromium `browser` project, run before each of the
// files its page runs (isolate: false). Chromium implements everything
// setup.ts polyfills for happy-dom (ResizeObserver, element.animate,
// execCommand, matchMedia, localStorage), so none of those shims belong
// here; importing them would paper over the real engine the project
// exists to exercise.
//
// Each file is opened here and retired after its own hooks
// (browserFiles.ts). Module-level state between tests is reset by the
// registry, as in the happy-dom projects (config/testResets.ts). The app's
// fonts and stylesheet load once for the page, so every file measures and
// styles against the same cascade whichever file ran first.
import { browserFiles } from './browserFiles';
import { shippedFontsLoaded } from './browserFonts';
// The app has components that use no rune, and its bundle turns Svelte's
// legacy mode on as it loads, so every effect outside a component runs by
// legacy rules in the app. Every test file runs that way too, whichever
// file of a worker or page loads such a component first.
import 'svelte/internal/flags/legacy';
import { installFileHooks } from './resetRegistry';
import { afterAll, beforeAll, beforeEach } from 'vitest';
import '../fonts';
import '../app.css';
import './helpers/firstDivergence';
import { resetFrontendPreferencesForTest } from '../lib/stores/frontendPreferences.svelte';
import { resetClientDeviceNameForTest } from '../lib/stores/clientDeviceName.svelte';
import { writeFrontendValue } from '../lib/stores/frontendStorage';
import { installWaitForBackoff } from './waitForBackoff';
import { configure } from '@testing-library/svelte';
import { SETTLE_TIMEOUT_MS } from './helpers/browserFrames';

const file = (globalThis as { __vitest_worker__?: { filepath?: string } }).__vitest_worker__?.filepath;
if (file === undefined) throw new Error('setup.browser.ts: Vitest named no test file for this setup');
// Named from src/, as the unit runner names a file.
await browserFiles.open(file.slice(file.lastIndexOf('/src/') + 1));
// Registered first, so it runs after every other afterAll of the file.
afterAll(async () => {
  const errors = await browserFiles.retire();
  if (errors.length === 1) throw errors[0];
  if (errors.length > 1) throw new AggregateError(errors, errors.map((error) => error.message).join('\n'));
});

installFileHooks();
installWaitForBackoff();
// Testing Library's default of 1 s is shorter than a cold mount takes on a
// page that shares a busy host with the other pages.
configure({ asyncUtilTimeout: SETTLE_TIMEOUT_MS });

// Layout assertions measure text. Without the app's own faces they would
// measure whatever fallback font the host has installed, which differs by
// platform. @font-face loads lazily, so the shipped faces load up front.
beforeAll(shippedFontsLoaded);

beforeEach(() => {
  // The page focus outlives a test. The app reads it (document.hasFocus()
  // in VirtualList's focus keeping, the clipboard and screen presence), so
  // each test starts with its frame focused, whatever a prior test or file
  // left focused.
  window.focus();
  if (!document.hasFocus()) throw new Error('setup.browser.ts: window.focus() did not give the test frame the page focus');
  // Real browser storage survives between files; backend settings only seed
  // missing preferences and cannot undo a prior fixture's local UI choices.
  writeFrontendValue('preferences', {});
  resetFrontendPreferencesForTest({});
  writeFrontendValue('device-name', null);
  resetClientDeviceNameForTest();
});
