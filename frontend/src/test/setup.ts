// Setup for the happy-dom projects: the polyfills happy-dom lacks and the
// between-test steps of config/testResets.ts, which the reset registry runs
// for the modules a test file loads. This file imports no app module, so a
// change to one selects only the test files that import it.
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
