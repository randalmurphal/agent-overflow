// The contract for what runs between tests in the happy-dom and browser
// projects. testResetsPlugin.ts registers each module when it loads, and
// resetRegistry.ts runs what this file says for the modules a test file
// loaded, so a test file pays only for the modules it loads.
//
// Resets by name: after every test, each export named `reset…ForTest` or
// `clear…ForTest` (with or without a leading `__`) of a loaded module
// runs, when the transform sees that it takes no required argument.
//
// The contract of such an export: it returns its own module to the state
// the module had just after it loaded, and it breaks no other module's
// registration (a listener, a step or a source another module installed,
// at its load or when it made something that outlives these steps), and
// it calls no backend. It resets its own module only; another module's
// state is that module's own reset's. Resets are idempotent, so a reset
// that also calls another module's reset repeats work and changes nothing.
// A registration into another module is wiring (below), which a reset
// releases and the registry installs again, so every reset keeps the
// contract. An export that requires an argument is never called by name; a
// module opts it in by naming it in POSTURE or FIRST below with a `run` that
// passes the argument.
//
// Order after each test: FIRST in its order, then every other reset in
// module load order (a module's imports load, and reset, before it). FIRST
// stops what calls the mocks or writes storage, resets the mocks and wipes
// storage, so a reset that re-arms against the runtime or binding mocks
// (event listeners, default answers) or reads storage sees the next test's.
//
// Wiring by name: each export named `wire…` (lib/utils/store.svelte.ts
// `store.wiring`) of a loaded module runs as the module loads and again at
// the end of every reset between tests, in module load order. A mid-test
// reset of some modules (resetRegistry.resetModules) runs their stores'
// `restart` instead, which keeps their registries and wiring, so the
// registrations between modules all stay. It is the module's registration into other
// modules, which the app installs at boot (src/lib/stores/wireAppStores.ts);
// a reset releases it, so it must install nothing while installed. It takes
// no argument. A registration a test makes itself (an install App calls at
// startup, say) is released by the reset like the module state it lives in.
//
// Stores: each top-level `const x = createStore()` (lib/utils/store.svelte.ts)
// registers `x.reset` under the name `x`, which runs after every test before
// the module's reset exports. POSTURE and FIRST may name
// a store binding as they name an export.
//
// A module with state and neither a store nor a reset export keeps that
// state across tests, and in the `unit` project across the files of a
// worker, which evaluates each module once; lib/moduleStateRatchet.test.ts
// freezes those under lib/stores/.
//
// Modules are named by path from frontend/, or from node_modules/ for a
// package. This file is read by the transform as well as by the registry,
// so it imports types only.
import type * as TransportStatus from '../../lib/stores/transportStatus.svelte.ts';
import type * as PageHost from '../../lib/transport/pageHost.ts';
import type * as Scopes from '../../lib/transport/scopes.ts';

export const RESET_REGISTRY_KEY = 'agent-overflow.test.resetRegistry';

/** The shape a reset export must have to run by name. */
export const RESET_NAME = /^(?:__)?(?:reset|clear)\w*ForTest$/;

/** The suffix of the registered name of a store's `restart`, beside its
 * `reset` under the binding's own name. */
export const RESTART_SUFFIX = '#restart';

/** The shape of an export that installs a module's wiring after every reset. */
export const WIRE_NAME = /^wire[A-Z]\w*$/;

/** The wirings `source` exports, as the test transform takes them
 * (`export function wire…()`), and any other export of a wire-named
 * binding, which the transform refuses. A source scan reads them here. */
export function wiringExports(source: string): { declared: string[]; other: string[] } {
  const declared = [...source.matchAll(/^\s*export\s+(?:async\s+)?function\s+(wire[A-Z]\w*)\s*\(/gm)].map((match) => match[1]!);
  const other = [...source.matchAll(/^\s*export\s+(?:const|let|var|class)\s+(wire[A-Z]\w*)\b/gm)].map((match) => match[1]!);
  // An export list of local bindings (a re-export `from` another module is
  // that module's wiring): each name it exports, after any `as`.
  for (const [, list] of source.matchAll(/^\s*export\s*\{([^}]*)\}(?!\s*from\b)/gm)) {
    for (const entry of list!.split(',')) {
      const name = entry.trim().split(/\s+as\s+/).pop()!;
      if (WIRE_NAME.test(name)) other.push(name);
    }
  }
  return { declared, other };
}

/** The between-test step that wipes localStorage and sessionStorage. */
export const STORAGE = 'storage' as const;

export type Exports = Record<string, unknown>;

export type Step = {
  readonly module: string;
  readonly name: string;
  /** Calls the export, for one that takes arguments. Without it the export
   * is called with none. It receives that export only. */
  readonly run?: (fn: never) => unknown;
};

function step(module: string, name: string): Step;
function step<M, K extends keyof M & string>(module: string, name: K, run: (fn: M[K]) => unknown): Step;
function step(module: string, name: string, run?: (fn: never) => unknown): Step {
  return { module, name, run };
}

/** Run before every test, for the modules loaded by then: the state the app
 * is in at boot that the unit suite has no boot to reach. A module also
 * gets its steps as it loads, in a test, a hook or the file's imports. A
 * step that reads a module of its import cycle still loading runs when the
 * next module loads, and fails the test if none does before it ends. */
export const POSTURE: readonly Step[] = [
  // App starts the sidebar rows' continuity at boot; so does every test.
  step('src/lib/stores/sidebarEntryContinuity.svelte.ts', 'startSidebarEntryContinuity'),
  // With no transport the status snapshot is `disconnected`, which suspends
  // every connection-gated store. A test that cares about an outage drives it.
  step<typeof TransportStatus, '__setTransportStatusForTest'>('src/lib/stores/transportStatus.svelte.ts', '__setTransportStatusForTest', (set) =>
    set({ status: 'connected', nextAttemptAt: null })),
  // With no bootstrap fetch nothing resolves the page's grants, and scopes.ts
  // throws in test mode on a read before they resolve. Pin the embedded
  // webview's answer: the owner's own screen, every scope.
  step<typeof PageHost, 'setHostWindowFromBootstrap'>('src/lib/transport/pageHost.ts', 'setHostWindowFromBootstrap', (set) => set(true)),
  step<typeof Scopes, 'setPageGrantsFromBootstrap'>('src/lib/transport/scopes.ts', 'setPageGrantsFromBootstrap', (set) => set(false)),
  // The app installs this at boot (src/main.ts), so a refused call reads in
  // a test as it does there; a test of the transport's own sentence
  // uninstalls it for its duration.
  step('src/lib/stores/versionMismatch.ts', 'installVersionMismatchWording'),
  // The app installs this at boot (src/main.ts), so a connection failure
  // names its computer in a test as it does there.
  step('src/lib/stores/attachedBackends.svelte.ts', 'installConnectionErrorNaming'),
];

/** Run first after every test, in this order. */
export const FIRST: readonly (Step | typeof STORAGE)[] = [
  step('src/lib/stores/diffReviewComments.svelte.ts', 'store'),
  // Unmount before any store resets, so no component reacts to them.
  step('@testing-library/svelte/src/pure.js', 'cleanup'),
  // A test store's cleanups may call the binding mocks.
  step('src/test/helpers/testStore.ts', 'resetTestStores'),
  step('src/test/helpers/buildVariant.ts', 'resetBuildVariantPage'),
  // Clear every pane the test created, as closing it does: a pane's replica
  // write-back fires 2s after its sync, into the next test's replica.
  step('src/test/openThreadPanes.ts', 'clearOpenThreadPanes'),
  // Panes hold timers that call the binding mocks; clear them while the
  // mocks are still installed.
  step('src/lib/stores/panes.svelte.ts', 'store'),
  // Proposed-plan refresh schedulers debounce ListThreadProposedPlans; stop
  // them and clear cached plans while the mocks are still installed.
  step('src/lib/stores/proposedPlans.svelte.ts', 'store'),
  // Review diffs hold handles the backend keeps, and the Pull requests and
  // Pipelines pages hold subscriptions through effects that react to the
  // resets below (a scope or backend reset re-runs their grant gate): let
  // them go while the mocks are still installed.
  step('src/lib/stores/reviewPane.svelte.ts', 'store'),
  step('src/lib/stores/reviewPanePinned.svelte.ts', 'store'),
  step('src/lib/stores/pullsPage.svelte.ts', 'store'),
  step('src/lib/stores/pipelinesPage.svelte.ts', 'store'),
  // Git status entries hold subscriptions and the `git:status` listener:
  // drop them while the mocks are still installed, before the next test's
  // transport pin could re-source one.
  step('src/lib/stores/gitStatusStore.svelte.ts', 'store'),
  step('src/test/helpers/backends.ts', 'resetStagedBackends'),
  step('src/test/mocks/wailsio-runtime.ts', 'resetWailsMocks'),
  step('src/test/mocks/bindings-app.ts', 'resetBindingMocks'),
  step('src/test/mocks/attachmentTransfer.ts', 'resetAttachmentTransferMocks'),
  // The size priors flush on a debounce; stop it before the wipe so it
  // cannot write into the next test's storage.
  step('src/lib/utils/virtual/priors.ts', 'clearAllThreadSizePriorsForTest'),
  step('src/lib/utils/virtual/priorsStorage.ts', '__resetSizePriorsStorageForTest'),
  STORAGE,
  // appStorage's in-memory buckets outlive the storage wipe.
  step('src/lib/stores/appStorage.ts', 'memory'),
];

function byModule(ids: Iterable<readonly [string, string]>): Map<string, Set<string>> {
  const named = new Map<string, Set<string>>();
  for (const [module, name] of ids) {
    const names = named.get(module) ?? new Set<string>();
    names.add(name);
    named.set(module, names);
  }
  return named;
}

/** Every module POSTURE and FIRST name, with the exports they call. */
export function stepExports(): Map<string, Set<string>> {
  return byModule([...POSTURE, ...FIRST].flatMap((entry) => (entry === STORAGE ? [] : [[entry.module, entry.name] as const])));
}
