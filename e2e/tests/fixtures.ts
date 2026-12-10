// Shared Playwright fixtures: one harness backend per worker, reset to
// a blank slate before every test, two paired backends per worker on the
// same terms, and the page error and CSP checks. They extend
// tests/base-test.ts, which carries the gate's rules. Import { test, expect }
// from here, or from tests/base-test.ts in a spec that launches its own
// harnesses, never from '@playwright/test'.
import * as path from 'node:path';
import type { Page } from '@playwright/test';
import { test as base, expect } from './base-test.js';
import { launchHarness, type HarnessApp, type HarnessMockEventData } from '../src/harness.js';
import { webkitKeychainHome } from '../src/webkit-keychain.js';
import { expectBuildBoxPaired, pairBuildBox, type BuildBoxPair } from './build-box-helpers.js';

interface WorkerFixtures {
  harnessWorker: HarnessApp;
  pairedHarnessWorker: BuildBoxPair;
}

interface TestFixtures {
  harness: HarnessApp;
  /**
   * Two backends of their own, paired once per worker as pairBuildBox
   * pairs them: `remote` is `home`'s agent computer Build box. Both are
   * reset before every test, and a test that leaves the pairing changed
   * fails, so a spec that unpairs, renames, disables, restarts or stops
   * either one launches its own (launchHarness).
   */
  pairedHarness: BuildBoxPair;
  harnessFailureDiagnostics: { app?: HarnessApp; pair?: BuildBoxPair };
  /**
   * Every uncaught error thrown by a page in a browser context the test
   * created, the `page` fixture's included, stack first.
   */
  pageErrors: string[];
  /**
   * Set through `test.use({ expectPageErrors: true })` by a spec that
   * provokes a page error on purpose. That spec asserts on `pageErrors`
   * itself; every other spec fails at teardown when a page threw.
   */
  expectPageErrors: boolean;
}

/**
 * The running test's page-error list. A browser context binds the list
 * current when it is created, so a context the test opens reports to
 * that test and a context from a `beforeAll` reports to none.
 */
let currentPageErrors: string[] | undefined;

/**
 * The worker backend fixture's own timeout. It sits above `launchBudgetMs()`
 * (src/harness-launch-step.ts), so a launch step that stalls fails naming
 * itself before Playwright's timeout fires.
 */
export const HARNESS_WORKER_TIMEOUT_MS = 90_000;

/**
 * A page error as text that is never blank: WebKit can report an empty
 * `stack`, which `stack ?? message` keeps, dropping the message.
 */
function describePageError(error: Error): string {
  const stack = error.stack?.trim() ?? '';
  const head = [error.name, error.message].filter(Boolean).join(': ');
  if (stack && (!error.message || stack.includes(error.message))) return stack;
  if (stack) return `${head}\n${stack}`;
  return head || `a page error with no name, message or stack: ${JSON.stringify(String(error))}`;
}

export const test = base.extend<TestFixtures, WorkerFixtures>({
  harnessWorker: [
    async ({}, use) => {
      const app = await launchHarness();
      await use(app);
      await app.close();
    },
    { scope: 'worker', timeout: HARNESS_WORKER_TIMEOUT_MS },
  ],
  // A launch or pairing that fails leaves each backend that started its
  // diagnostics, and its root under AO_E2E_KEEP_FAILED_ROOT=1, before it
  // is closed; the failing test's error names where.
  pairedHarnessWorker: [
    async ({}, use, workerInfo) => {
      const names = ['home', 'remote'] as const;
      const launches = await Promise.allSettled([launchHarness(), launchHarness()]);
      const started = launches.flatMap((launch, index) =>
        launch.status === 'fulfilled' ? [[names[index], launch.value] as const] : [],
      );
      let pair: BuildBoxPair;
      try {
        const failed = launches.flatMap((launch) => (launch.status === 'rejected' ? [launch.reason] : []));
        if (failed.length > 0) throw failed.length === 1 ? failed[0] : new AggregateError(failed, 'both launches failed');
        const [[, home], [, remote]] = started;
        pair = { home, remote, computer: await pairBuildBox(home, remote) };
      } catch (error) {
        const dir = path.join(workerInfo.project.outputDir, `paired-setup-worker-${workerInfo.workerIndex}`);
        const more: unknown[] = [];
        try {
          await captureDiagnostics(started.map(([name, app]) => [app, path.join(dir, name)]));
        } catch (captureError) {
          more.push(captureError);
        }
        more.push(...(await closeAll(started.map(([, app]) => app))));
        const where = started.length > 0 ? `; diagnostics of ${started.map(([name]) => name).join(' and ')} in ${dir}` : '';
        const also = more.map((cause) => `; ${(cause as Error).message}`).join('');
        throw new AggregateError(
          [error, ...more],
          `setting up the paired worker backends failed: ${(error as Error).message}${where}${also}`,
        );
      }
      try {
        await use(pair);
      } finally {
        const failures = await closeAll([pair.home, pair.remote]);
        if (failures.length > 0) throw new AggregateError(failures, 'closing the paired worker backends failed');
      }
    },
    { scope: 'worker', timeout: HARNESS_WORKER_TIMEOUT_MS },
  ],
  // WebKit launches with a HOME of its own keychain (src/webkit-keychain.ts).
  launchOptions: [
    async ({ launchOptions, browserName }, use) => {
      if (browserName !== 'webkit') {
        await use(launchOptions);
        return;
      }
      const keychain = await webkitKeychainHome();
      try {
        await use(keychain.env ? { ...launchOptions, env: { ...keychain.env, ...launchOptions.env, HOME: keychain.env.HOME } } : launchOptions);
      } finally {
        await keychain.close();
      }
    },
    { scope: 'worker' },
  ],
  // A test that fails while it holds the worker backend, including in the
  // reset below, leaves the backend's diagnostics beside its trace
  // (HarnessApp.writeDiagnostics). Auto fixtures set up first and tear down
  // last, so this sees failures from every other fixture's teardown too.
  // It depends on nothing, so a test that never asks for `harness` boots no
  // worker backend for it.
  harnessFailureDiagnostics: [
    async ({}, use, testInfo) => {
      const holder: { app?: HarnessApp; pair?: BuildBoxPair } = {};
      await use(holder);
      const failed = testInfo.status !== 'skipped' && testInfo.status !== testInfo.expectedStatus;
      if (!failed) return;
      const sides: Array<[HarnessApp, string]> = [];
      if (holder.app) sides.push([holder.app, testInfo.outputDir]);
      if (holder.pair) {
        sides.push([holder.pair.home, path.join(testInfo.outputDir, 'paired-home')]);
        sides.push([holder.pair.remote, path.join(testInfo.outputDir, 'paired-remote')]);
      }
      await captureDiagnostics(sides);
    },
    { auto: true, box: true },
  ],
  // The worker backend outlives the test, so its stderr tail is attached
  // here when the test failed, including a reset that failed.
  harness: async ({ harnessWorker, harnessFailureDiagnostics }, use, testInfo) => {
    harnessFailureDiagnostics.app = harnessWorker;
    try {
      await harnessWorker.awaitNoPages();
      await harnessWorker.reset();
    } catch (error) {
      await harnessWorker.attachStderr(testInfo);
      throw error;
    }
    await use(harnessWorker);
    if (testInfo.status !== testInfo.expectedStatus) await harnessWorker.attachStderr(testInfo);
  },
  // The paired backends get the worker backend's reset, and a check
  // HarnessReset does not make: it keeps pairings and device names, so
  // after a test that passed the pairing must be as pairBuildBox left it,
  // or that test fails. A failed test retires the worker and its pair.
  pairedHarness: async ({ pairedHarnessWorker: pair, harnessFailureDiagnostics }, use, testInfo) => {
    const sides = [pair.home, pair.remote];
    harnessFailureDiagnostics.pair = pair;
    const attachStderr = async () => {
      for (const app of sides) await app.attachStderr(testInfo);
    };
    try {
      for (const app of sides) await app.awaitNoPages();
      for (const app of sides) await app.reset();
    } catch (error) {
      await attachStderr();
      throw error;
    }
    await use(pair);
    if (testInfo.status !== testInfo.expectedStatus) {
      await attachStderr();
      return;
    }
    try {
      await expectBuildBoxPaired(pair);
    } catch (error) {
      await attachStderr();
      throw new Error(`the test left the paired backends changed: ${(error as Error).message}`, { cause: error });
    }
  },
  // Every test is also an uncaught-exception check. A component that throws
  // mid-render leaves stale DOM behind, which a functional assertion only
  // reports as a timeout. The browser hands every context it creates to the
  // running test's list, and each page in that context reports into it: the
  // `page` fixture's page, a second page the spec opens, and a page in a
  // context the spec creates itself. A page listener survives navigation and
  // reconnect, so nothing a page threw earlier in the test is lost.
  browser: [
    async ({ browser }, use) => {
      browser.on('context', (context) => {
        const errors = currentPageErrors;
        if (!errors) return;
        context.on('page', (page) => {
          page.on('pageerror', (error) => errors.push(describePageError(error)));
        });
      });
      await use(browser);
    },
    { scope: 'worker' },
  ],
  expectPageErrors: [false, { option: true }],
  pageErrors: [
    async ({ expectPageErrors }, use) => {
      const errors: string[] = [];
      currentPageErrors = errors;
      try {
        await use(errors);
      } finally {
        currentPageErrors = undefined;
      }
      if (!expectPageErrors) {
        expect(
          errors,
          `a page threw ${errors.length} uncaught error(s); fix the cause in the app, or ` +
            'opt the spec out with test.use({ expectPageErrors: true }) if it provokes them on purpose:\n\n' +
            errors.join('\n\n'),
        ).toEqual([]);
      }
    },
    { auto: true },
  ],

  // Every test in the suite is also a Content-Security-Policy check, for
  // whatever it happens to render. The shipped policy
  // (internal/transport.CSPProduction) is derived from what the bundle was
  // observed to load, so the failure mode it has is a load nobody thought
  // of: the engine refuses it, the app quietly renders without it, and no
  // assertion in a functional test notices a missing image or an inert
  // script. This suite drives the real bundle through the real server in a
  // real engine, which makes it the one place that can see the refusal.
  //
  // Collected in Node rather than on `window` so a test that navigates more
  // than once cannot lose the violations from its earlier page — an init
  // script re-runs per navigation and would reset a page-side array.
  page: async ({ page }, use) => {
    const expectNoCspViolations = await watchCspViolations(page);
    await use(page);
    expectNoCspViolations();
  },
});

/**
 * Keeps each backend's data root under AO_E2E_KEEP_FAILED_ROOT=1 and writes
 * its diagnostics into its directory. Each is captured on its own, so one
 * that fails never skips another; every failure is thrown together after.
 */
async function captureDiagnostics(sides: ReadonlyArray<readonly [HarnessApp, string]>): Promise<void> {
  const failures: Error[] = [];
  for (const [app, dir] of sides) {
    if (process.env.AO_E2E_KEEP_FAILED_ROOT === '1') app.keepDataRoot();
    try {
      await app.writeDiagnostics(dir);
    } catch (error) {
      failures.push(error as Error);
    }
  }
  if (failures.length > 0) {
    throw new AggregateError(failures, `backend diagnostics failed: ${failures.map((error) => error.message).join('; ')}`);
  }
}

/** Closes every backend, each on its own, and answers the errors of those that failed. */
async function closeAll(apps: readonly HarnessApp[]): Promise<unknown[]> {
  const closed = await Promise.allSettled(apps.map((app) => app.close()));
  return closed.flatMap((result) => (result.status === 'rejected' ? [result.reason] : []));
}

/**
 * Collects the Content-Security-Policy violations `page` reports from here
 * on, across its navigations, and returns the check that it reported none.
 * The `page` fixture's page has it; a spec calls it for a page of a context
 * it opens itself when that page stands in for a fixture page.
 */
export async function watchCspViolations(page: Page): Promise<() => void> {
  const violations: string[] = [];
  await page.exposeFunction('__aoReportCspViolation', (violation: string) => {
    violations.push(violation);
  });
  await page.addInitScript(() => {
    document.addEventListener('securitypolicyviolation', (event) => {
      const report = `${event.effectiveDirective || event.violatedDirective} refused ${
        event.blockedURI || '(inline)'
      }${event.sourceFile ? ` from ${event.sourceFile}:${event.lineNumber}` : ''}`;
      (
        window as unknown as { __aoReportCspViolation?: (value: string) => void }
      ).__aoReportCspViolation?.(report);
    });
  });
  return () => {
    expect(
      violations,
      'the page reported Content-Security-Policy violations: either the load is legitimate and ' +
        'internal/transport.CSPProduction has to admit it (with the reason recorded on the ' +
        'constant), or it is a load the app should not be making',
    ).toEqual([]);
  };
}

export { expect };

/**
 * Shapes of the harness events the tests await. One definition, owned by
 * the wire client: a spec reading a new report field must not have to
 * find two copies of it.
 */
export type HarnessMockEvent = HarnessMockEventData;

export interface SeedResult {
  projects: Array<{
    projectId: string;
    path: string;
    threadIds: string[];
    workItemIds: string[];
  }>;
}
