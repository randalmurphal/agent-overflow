// Setup for the happy-dom projects: the polyfills happy-dom lacks and the
// between-test steps of config/testResets.ts, which the reset registry runs
// for the modules a test file loads. This file imports no app module, so a
// change to one selects only the test files that import it.
// The app has components that use no rune, and its bundle turns Svelte's
// legacy mode on as it loads, so every effect outside a component runs by
// legacy rules in the app. Every test file runs that way too, whichever
// file of a worker or page loads such a component first.
import 'svelte/internal/flags/legacy';
import { installFileHooks } from './resetRegistry';
// Holds the panes the thread-pane-tracking transform records; registered
// here because no app module imports it.
import './openThreadPanes';
import '@testing-library/jest-dom/vitest';
import './helpers/firstDivergence';
import { installWaitForBackoff } from './waitForBackoff';
import './happyDomPolyfills';

installFileHooks();
installWaitForBackoff();
