import { defineConfig, defineProject, configDefaults } from 'vitest/config';
import type { InlineConfig } from 'vitest/node';
import { svelte } from '@sveltejs/vite-plugin-svelte';
import tailwindcss from '@tailwindcss/vite';
import { playwright } from '@vitest/browser-playwright';
import { globSync, readFileSync } from 'node:fs';
import { availableParallelism } from 'node:os';
import { resolve } from 'node:path';
import { threadPaneTracker } from './src/test/config/threadPaneTracker.ts';
import { testResetsPlugin } from './src/test/config/testResetsPlugin.ts';
import { rawImportsPlugin } from './src/test/config/rawImportsPlugin.ts';
import { importTrackerPlugin } from './src/test/config/importTrackerPlugin.ts';
import { expectFrozenIsolatedFiles, usesModuleGraphApi } from './src/test/config/moduleGraphApi.ts';
import { StalledPageWatchdog } from './src/test/stalledPageWatchdog.ts';
import { PAGE_VERSION_GLOBAL } from './scripts/bundleId.ts';

// There is no `svelte.config.js` (see vite.config.ts for why). Saying so
// keeps the plugin from logging "no Svelte config found" once per project
// on every run.
const svelteOptions = { configFile: false } as const;

// The page's own release (src/lib/pageVersion.ts). Tests read the package
// version as it is, so a test's expected sentence does not move per run.
const pageVersionDefine = {
  [PAGE_VERSION_GLOBAL]: JSON.stringify(JSON.parse(readFileSync(resolve(import.meta.dirname, 'package.json'), 'utf8')).version),
};

// Shared resolve config for the happy-dom suite. Use the browser entry for
// Svelte so `mount()` is available in tests (without this Vitest resolves
// svelte's `default` export -> index-server.js -> lifecycle_function_unavailable).
// Aliases `@wailsio/runtime` and the generated Wails bindings to deterministic
// fakes in `src/test/mocks/`. Each project gets its own copy: the svelte
// plugin appends to `conditions` in place, and a shared array would carry
// another project's append in an order that varies by run, which changes
// the key of every module in Vitest's module cache (`fsModuleCache`).
const happyDomResolve = () => ({
  conditions: ['browser'],
  alias: [
    { find: '@wailsio/runtime', replacement: resolve(import.meta.dirname, 'src/test/mocks/wailsio-runtime.ts') },
    // Matches the relative path that lib/stores/bindings.ts imports from.
    // Both the worktree path and any nested depth resolve to the mock.
    { find: '../../../bindings/agent-overflow/app.js', replacement: resolve(import.meta.dirname, 'src/test/mocks/bindings-app.ts') },
    { find: '../../../bindings/agent-overflow/internal/provider/models.js', replacement: resolve(import.meta.dirname, 'src/test/mocks/bindings-models.ts') },
    // Vitest's loader can't parse raw CSS imported outside of a Svelte
    // `<style>` block -- `lib/markdown`'s Math element does
    // `import 'katex/dist/katex.min.css'`, which would crash component tests
    // with "Unknown file extension '.css'". Stub it explicitly.
    { find: 'katex/dist/katex.min.css', replacement: resolve(import.meta.dirname, 'src/test/mocks/empty-css.ts') },
  ],
});

// Tests import repository files outside frontend/ with `?raw` (Go sources,
// shared test vectors, harness scenarios), which Vite refuses for a file
// outside `server.fs.allow`. Only the test projects allow the repository;
// the app's dev server is configured in vite.config.ts.
const repoServer = { fs: { allow: ['..'] } };

const unitInclude = ['src/**/*.{test,spec}.{ts,js}'];
// Real-browser layout tests run in the `browser` project below.
const unitExclude = [...configDefaults.exclude, 'src/**/*.browser.{test,spec}.{ts,js}'];

// `unit` files share workers, which evaluate each app module once, and
// Vitest keeps a mocked module's exports by module id for the life of the
// worker, so a later file mocking the same module would get the earlier
// file's mock. Files that mock, unmock or re-evaluate modules therefore run
// in `unit-isolated`, which gives each file a fresh context. The `browser`
// page does the same, and its such files run in `browser-isolated`.
const browserInclude = ['src/**/*.browser.{test,spec}.{ts,js}'];
const moduleGraphFiles = (include: string[]) => globSync(include, {
  cwd: import.meta.dirname,
  exclude: (path) => path.includes('node_modules'),
}).filter((file) => usesModuleGraphApi(readFileSync(resolve(import.meta.dirname, file), 'utf8')));
const moduleMockFiles = moduleGraphFiles(unitInclude).filter((file) => !/\.browser\.(test|spec)\.[tj]s$/.test(file));
const browserModuleMockFiles = moduleGraphFiles(browserInclude);
const isolatedFiles = JSON.parse(readFileSync(resolve(import.meta.dirname, 'src/test/config/isolatedFiles.json'), 'utf8')) as { unit: string[]; browser: string[] };
expectFrozenIsolatedFiles('unit', moduleMockFiles, isolatedFiles.unit);
expectFrozenIsolatedFiles('browser', browserModuleMockFiles, isolatedFiles.browser);

// A test or hook that runs this long is hung. The limit only catches a
// hang: it sits far above any test's run time on a loaded CI runner, where
// a correct test can take several times longer than locally.
const HANG_TIMEOUT_MS = 60_000;

// Vitest blanks every CSS module in these projects, and its test matches
// `.css?raw` too, so a test reading a stylesheet as text would read ''.
// Processing `?raw` ids leaves them to Vite, which returns the text.
const rawCss = { include: [/[?&]raw\b/] };

// A browser page that stops running JavaScript cannot fire its own test or
// hook timeout, so its run would wait for the CI job's. A live page fails any
// test or hook at HANG_TIMEOUT_MS and reports it, so a running browser file,
// or a run with no file running, that reports nothing for this long usually
// has a stalled page; the watchdog then ends the run naming what it saw
// (src/test/stalledPageWatchdog.ts).
const STALLED_PAGE_MS = 90_000;

const unitTestOptions = {
  environment: 'happy-dom',
  testTimeout: HANG_TIMEOUT_MS,
  hookTimeout: HANG_TIMEOUT_MS,
  environmentOptions: {
    happyDOM: {
      settings: {
        navigation: {
          // Component tests assert iframe attributes and mocked
          // postMessage behavior; they do not need happy-dom to perform
          // real child-frame navigations. Letting those fetches
          // run leaves aborted async tasks behind during cleanup and
          // floods stderr with teardown noise.
          disableChildFrameNavigation: true,
        },
      },
    },
  },
  globals: false,
  css: rawCss,
  setupFiles: ['./src/test/scrollGridMock.ts', './src/test/setup.ts'],
  // Svelte 5 component imports are ESM-first; keep transforms minimal.
  server: {
    deps: {
      inline: [/@testing-library\/svelte/, /svelte/],
    },
  },
} satisfies InlineConfig;

// One worker process and happy-dom window run many files. Its runner
// retires each file before the next starts (src/test/sharedWorkerRunner.ts)
// and fails a file that leaves a global changed; the import tracker lets it
// wait for the dynamic imports a file started. Exported for the runner's
// own test, which runs fixture files in this project's setting
// (src/test/sharedWorker/vitest.config.ts).
export const unitProject = defineProject({
  plugins: [svelte(svelteOptions), threadPaneTracker(import.meta.dirname), testResetsPlugin(import.meta.dirname), rawImportsPlugin(), importTrackerPlugin(import.meta.dirname)],
  server: repoServer,
  resolve: happyDomResolve(),
  define: pageVersionDefine,
  test: {
    ...unitTestOptions,
    name: 'unit',
    isolate: false,
    runner: './src/test/sharedWorkerRunner.ts',
    setupFiles: [...unitTestOptions.setupFiles, './src/test/sharedWorkerStart.ts'],
    include: unitInclude,
    exclude: [...unitExclude, ...moduleMockFiles],
  },
});

// The real-Chromium projects. `browser` runs its files in one page
// (isolate: false), retired between files by setup.browser.ts
// (src/test/browserFiles.ts); `browser-isolated` gives each file that uses
// the module-graph API a page of its own. Exported for the lifecycle's own
// check, which runs fixture files in this setting
// (src/test/browserFiles/vitest.config.ts).
export function browserProject(name: string, include: string[], exclude: string[], isolate: boolean) {
  return defineProject({
    // Mounting real Svelte components (MessageTimeline + rows) in the
    // browser project needs the svelte plugin AND the same bindings/runtime
    // aliases the unit project uses -- otherwise component imports of the
    // generated Wails bindings resolve to the real transport client and the
    // mount throws. tailwindcss stays so app.css compiles against the real
    // cascade. Order: svelte first so .svelte transforms run before tailwind
    // post-processes the emitted CSS.
    plugins: [svelte(svelteOptions), tailwindcss(), testResetsPlugin(import.meta.dirname), rawImportsPlugin()],
    server: repoServer,
    resolve: happyDomResolve(),
    define: pageVersionDefine,
    // Scan the browser test files (and their component imports) up front
    // so Vite's dep optimizer pre-bundles everything they reach. Without
    // this, deps discovered mid-run (@testing-library/svelte from the
    // setup file; lucide icons / streamdown / idiomorph from mounting the
    // real MessageTimeline) trigger a re-optimize + full reload that
    // fails collection ("failed to find the current suite") on the first
    // run after a cache wipe.
    optimizeDeps: {
      include: [
        '@testing-library/svelte',
        'katex',
        '@lucide/svelte/icons/circle',
        '@lucide/svelte/icons/circle-check',
        '@lucide/svelte/icons/text-wrap',
        '@lucide/svelte/icons/arrow-up-down',
        '@lucide/svelte/icons/folder-git-2',
        '@lucide/svelte/icons/list-filter',
        '@lucide/svelte/icons/link',
        '@lucide/svelte/icons/smile-plus',
      ],
      entries: [
        'src/**/*.browser.{test,spec}.{ts,js}',
        'src/test/setup.browser.ts',
      ],
    },
    test: {
      name,
      include,
      exclude,
      isolate,
      testTimeout: HANG_TIMEOUT_MS,
      hookTimeout: HANG_TIMEOUT_MS,
      // Run after the unit projects, not beside them. Playwright drives
      // Chromium from Vitest's main thread, which also transforms modules
      // for every unit worker and stays saturated while they run. A pointer
      // action is a chain of CDP round trips, each queued behind that work,
      // so on a loaded host it outlives the test's deadline. The isolated
      // files follow, so the two projects never run pages side by side.
      sequence: { groupOrder: isolate ? 2 : 1 },
      // Browser files wait on painted frames and timers, not CPU: on four
      // cores Vitest's default of one page per core but one keeps the CPU
      // about 6% busy. Six pages per core starve the frames that per-frame
      // motion tests sample; three do not. Twelve is Vitest's own cap.
      maxWorkers: Math.min(12, 3 * availableParallelism()),
      // Chromium needs none of setup.ts's happy-dom polyfills: only the
      // file and test resets (see the file).
      setupFiles: ['./src/test/setup.browser.ts'],
      // The page's server binds the IPv4 loopback, not `localhost`:
      // where that name is ::1 alone the server does not answer on
      // 127.0.0.1, and tests load an image from the page's other
      // loopback name (Chromium reaches `localhost` on either address).
      api: { host: '127.0.0.1' },
      browser: {
        enabled: true,
        provider: playwright(),
        headless: true,
        instances: [{ browser: 'chromium' }],
        // These are geometry assertions on invisible off-screen divs; a
        // failure screenshot is useless and would litter the tree with
        // `.vitest/attachments/` byproducts.
        screenshotFailures: false,
      },
    },
  });
}

// Projects:
//  - `unit` and `unit-isolated`: the default happy-dom component/store suite,
//    split by module mocking as described above. Deliberately does NOT
//    load tailwindcss -- those tests render against mocked bindings and don't
//    exercise styles, and tailwind's plugin resolves project-level paths we'd
//    otherwise have to stub.
//  - `browser` and `browser-isolated`: real-Chromium layout suite, split by
//    module mocking as the unit projects are. happy-dom reports zero geometry, so
//    pixel invariants (a row's trailing margin must stay inside its content box;
//    markdown rows stay flush) can only be verified with a real layout engine.
//    Loads tailwindcss so the setup can load the production app.css and tests
//    assert against the real cascade. Files matched by `*.browser.test.ts`.
//  - `manual`: operator-driven investigation drivers, matched by `*.manual.ts`.
//    They need a locally generated corpus that cannot be committed, and a
//    genuine finding WEDGES THE WORKER rather than failing an assertion —
//    which is the repro signal, and precisely why they must never be
//    collectable by a gate. A separate project (rather than a naming
//    convention alone) is what makes that structural: `*.manual.ts` matches
//    neither other project's include glob, and no project runs unless it is
//    named.
//
// The default `pnpm test` runs ONLY the two unit projects, so the `make test` /
// `make verify` gate needs no browser binary (`make install` does not provision
// one). Run the browser suite explicitly with `pnpm test:browser`, which needs
// `pnpm exec playwright install chromium`; run a manual driver with
// `pnpm test:manual`.
export default defineConfig({
  test: {
    // `--changed` selects the test files whose imports reach a changed file.
    // These inputs reach every test file without an import, so a change to
    // one runs everything: the frontend's lockfile (dependency versions), its
    // TypeScript config (transform options), and the files this config
    // loads: those in src/test/config/ (the transforms and the between-test
    // contract) and the stalled-page watchdog, with its package.json and
    // this config. Vitest follows a project's runner itself. They
    // are this directory's own: Vitest's defaults match any package.json and
    // config in the repository, so e2e/package.json would run every file.
    forceRerunTriggers: [
      resolve(import.meta.dirname, 'package.json'),
      resolve(import.meta.dirname, '{vitest,vite}.config.*'),
      resolve(import.meta.dirname, 'pnpm-lock.yaml'),
      resolve(import.meta.dirname, 'tsconfig*.json'),
      resolve(import.meta.dirname, 'src/test/config/**'),
      resolve(import.meta.dirname, 'src/test/stalledPageWatchdog.ts'),
    ],
    reporters: [...configDefaults.reporters, new StalledPageWatchdog({ boundMs: STALLED_PAGE_MS })],
    projects: [
      unitProject,
      {
        plugins: [svelte(svelteOptions), threadPaneTracker(import.meta.dirname), testResetsPlugin(import.meta.dirname), rawImportsPlugin()],
        server: repoServer,
        resolve: happyDomResolve(),
        define: pageVersionDefine,
        test: {
          ...unitTestOptions,
          name: 'unit-isolated',
          // A fresh VM context per file in a reused process: about half the
          // cost of a process per file. Built-ins from `node:` modules come
          // from another realm, so `instanceof` against them can fail.
          pool: 'vmForks',
          include: moduleMockFiles,
          exclude: unitExclude,
        },
      },
      browserProject('browser', browserInclude, browserModuleMockFiles, false),
      browserProject('browser-isolated', browserModuleMockFiles, [], true),
      {
        // Same environment as `unit` — the drivers mount real components and
        // reach the same mocked bindings — with a disjoint include glob and a
        // timeout that lets a long sweep finish rather than being cut off
        // mid-corpus.
        plugins: [svelte(svelteOptions), threadPaneTracker(import.meta.dirname), testResetsPlugin(import.meta.dirname), rawImportsPlugin()],
        server: repoServer,
        resolve: happyDomResolve(),
        define: pageVersionDefine,
        test: {
          name: 'manual',
          environment: 'happy-dom',
          globals: false,
          css: rawCss,
          setupFiles: ['./src/test/scrollGridMock.ts', './src/test/setup.ts'],
          include: ['src/**/*.manual.ts'],
          testTimeout: 300_000,
          server: {
            deps: {
              inline: [/@testing-library\/svelte/, /svelte/],
            },
          },
        },
      },
    ],
  },
});
