// The test runner of the `unit` project (vitest.config.ts), whose workers
// run many files in one process against one happy-dom window. It opens
// each file just before Vitest collects it (`onBeforeCollect`) and retires
// it (sharedWorker.ts) before Vitest publishes the file's result, so a retirement failure is the
// file's first result, in the reporter and the exit code:
//   - a file that runs, in `onAfterRunSuite` for the file, after its last
//     hook and fixture teardown;
//   - a file whose tests are all skipped or todo, in `onBeforeRunSuite` for
//     the file: none of its code runs after that;
//   - a file that failed while loading, or was collected without a run
//     (`vitest list`, an editor's test explorer), in `onBeforeCollect` of
//     the worker's next file. Its result, already published, is sent again
//     with the retirement's errors.
// The worker's last file of that last kind is never retired; no test is
// left for what it leaves to reach.
// A file that opens after something was installed while no file was open
// fails for it the same way. A worker of a run with more than one worker
// gets a new runner for each file, so the lifecycle is the worker's, not a
// runner's (WorkerLifecycle). sharedWorkerRunner.test.ts fails when a
// Vitest upgrade stops calling these points or stops publishing a result
// they change.
//
// Limit: work a file leaves running that is neither a dynamic import nor
// a tracked listener or timer (a promise a Node API resolves later, a
// MessageChannel, a library's own lazy import) can still reach the next
// file. A listener, timer or import such work installs after the file
// retired and before the next one opens is released and fails the next
// file; one it installs later is the next file's.
import { posix } from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';
import { TestRunner, vi, type RunnerTestFile, type RunnerTestSuite, type VitestTestRunner } from 'vitest';
import { MODULE_LOAD_KEY, SHARED_WORKER_KEY, TRACK_IMPORT_KEY, WORKER_TIMEOUT_KEY } from './config/sharedWorkerKeys';
import { RESET_REGISTRY_KEY } from './config/testResets';
import type { ResetRegistry } from './resetRegistry';
import { sharedGlobalChanges, snapshotSharedGlobals, type SharedGlobalsSnapshot } from './sharedGlobals';
import { WorkerBody, WorkerFiles, retireFile, type OpenFile } from './sharedWorker';

// How long a file's dynamic imports may take to settle after its last
// hook. A test that awaits what it starts never waits here.
const IMPORT_BOUND_MS = 10_000;

// The part of Vite's module graph a worker evaluates modules into that
// retiring a file uses. Vitest keeps it on its runner without a public
// type; sharedWorkerRunner.test.ts fails when that changes.
type ModuleGraph = {
  getModulesByFile(file: string): ReadonlySet<object> | undefined;
  invalidateModule(node: object): void;
};

// happy-dom's control API on the environment's window.
type HappyDOM = { abort(): Promise<void>; setURL(url: string): void };

// A fresh window has an unfocused body, empty but for the mask sprites,
// with no selection, no attributes on <html> or <body>, no cookies and the
// configured URL.
// <head> keeps the styles Svelte injects once per component module.
async function resetDocument(body: WorkerBody, href: string | null): Promise<void> {
  await (window as unknown as { happyDOM: HappyDOM }).happyDOM.abort();
  (document.activeElement as HTMLElement | null)?.blur?.();
  document.getSelection()?.removeAllRanges();
  body.empty();
  for (const element of [document.documentElement, document.body]) {
    for (const name of element.getAttributeNames()) element.removeAttribute(name);
  }
  for (const cookie of document.cookie.split(';')) {
    const name = cookie.split('=')[0]?.trim();
    if (name) document.cookie = `${name}=; expires=Thu, 01 Jan 1970 00:00:00 GMT; path=/`;
  }
  if (href !== null && location.href !== href) (window as unknown as { happyDOM: HappyDOM }).happyDOM.setURL(href);
}

type Start = { readonly globals: SharedGlobalsSnapshot; readonly href: string };

// The open file: its path, its task once collected, its state, what was
// installed before it opened, and what it starts from once setup.ts ran.
type Open = { readonly path: string; task: RunnerTestFile | null; readonly file: OpenFile; readonly leftovers: Error | null; start: Start | null };

// The worker's one file lifecycle, a worker global that every runner of
// the worker uses: one set of wrappers, one open file.
class WorkerLifecycle {
  private readonly files: WorkerFiles;
  private readonly body = new WorkerBody();
  private current: Open | null = null;
  // The files the worker retired, in order, for a failure's report.
  private readonly ran: string[] = [];

  // Built before the first collection: the environment's window exists,
  // and no setup file has loaded an app module yet.
  constructor(private readonly modules: ModuleGraph) {
    const real = {
      setTimeout: globalThis.setTimeout,
      clearTimeout: globalThis.clearTimeout,
      setInterval: globalThis.setInterval,
      clearInterval: globalThis.clearInterval,
      setImmediate: globalThis.setImmediate,
      clearImmediate: globalThis.clearImmediate,
    };
    const files = new WorkerFiles(real);
    files.trackListeners(window);
    files.trackListeners(document);
    // happy-dom keeps a window resize listener for each MediaQueryList
    // change listener, out of reach of the window wrapper above.
    const matchMedia = window.matchMedia;
    window.matchMedia = function (this: Window, query: string): MediaQueryList {
      const list = matchMedia.call(this, query);
      files.trackListeners(list);
      return list;
    };
    files.trackTimers(globalThis);
    (globalThis as { [key: symbol]: unknown })[Symbol.for(TRACK_IMPORT_KEY)] = <T>(promise: Promise<T>, label: string) => files.track(promise, label);
    (globalThis as { [key: symbol]: unknown })[Symbol.for(MODULE_LOAD_KEY)] = (loading: boolean) => files.moduleLoading(loading);
    (globalThis as { [key: symbol]: unknown })[Symbol.for(WORKER_TIMEOUT_KEY)] = real.setTimeout;
    this.files = files;
  }

  /** Opens the file at `path`, named as Vitest names it (`name`). */
  open(path: string, name: string): void {
    this.current = { path, task: null, ...this.files.open(name), start: null };
  }

  /** The open file's task, once Vitest has collected it. */
  collected(task: RunnerTestFile): void {
    if (this.current?.path !== task.filepath) throw new Error(`Vitest collected ${task.filepath}, but ${this.current?.path ?? 'no file'} is open`);
    this.current.task = task;
  }

  /** Once setup.ts has run, before the test file is imported, so the test
   * file's module-scope changes count against it (sharedWorkerStart.ts). */
  startFile(): void {
    if (this.current === null) throw new Error('sharedWorkerStart.ts ran with no test file open');
    // The registry outlives the file, and only a setup file can give the
    // file its between-test hooks: without them no module resets.
    if (registry()?.takeFileHooksInstalled() !== true) {
      throw new Error(`installFileHooks() did not run for ${this.current.file.name}: a setup file of the unit project must call it (resetRegistry.ts)`);
    }
    this.current.start = { globals: snapshotSharedGlobals(), href: location.href };
  }

  /** Retires the open file, when it is `task` or `task` is omitted, and
   * returns it with what it did wrong. */
  async retire(task?: RunnerTestFile): Promise<{ readonly task: RunnerTestFile | null; readonly name: string; readonly errors: Error[] } | null> {
    const open = this.current;
    if (open === null || (task !== undefined && open.task !== task)) return null;
    this.current = null;
    const { start } = open;
    const errors = await retireFile(open.file, this.files, {
      takeUnansweredBindings: () => registry()?.takeUnansweredBindings() ?? [],
      restoreVitest: () => {
        vi.unstubAllGlobals();
        vi.unstubAllEnvs();
        vi.restoreAllMocks();
        // Vitest holds every mock that recorded a call, with its
        // arguments, until it is cleared.
        vi.clearAllMocks();
        vi.useRealTimers();
      },
      resetDocument: () => resetDocument(this.body, start?.href ?? null),
      globalChanges: () => (start === null ? [] : sharedGlobalChanges(start.globals)),
      importBoundMs: IMPORT_BOUND_MS,
      sleep: (ms, signal) => sleep(ms, undefined, { signal }),
    });
    if (open.leftovers !== null) errors.unshift(open.leftovers);
    // A file that failed before its setup finished has failed already.
    if (start === null && open.task?.result?.state !== 'fail') {
      errors.push(new Error(`sharedWorkerStart.ts did not run for ${open.file.name}: it must be the last setup file of the unit project`));
    }
    // Vitest evaluates each test file afresh and never imports a retired
    // one again: drop its exports, code and source map from the graph.
    for (const node of this.modules.getModulesByFile(open.path) ?? []) this.modules.invalidateModule(node);
    const before = this.ran.slice();
    this.ran.push(open.file.name);
    if (errors.length > 0 || open.task?.result?.state === 'fail') errors.push(workerOrder(open.file.name, before));
    return { task: open.task, name: open.file.name, errors };
  }
}

const registry = () => (globalThis as { [key: symbol]: ResetRegistry | undefined })[Symbol.for(RESET_REGISTRY_KEY)];

/** Which files ran before `name` in its worker, in order: a failure that
 * depends on one of them reproduces with them run first in one worker. */
function workerOrder(name: string, before: readonly string[]): Error {
  if (before.length === 0) return new Error(`${name} was the first file its worker ran`);
  return new Error(`${name} ran after these files in its worker, in order:\n  ${before.join('\n  ')}`);
}

/** The worker's lifecycle, built by the first runner that asks. */
function workerLifecycle(runner: TestRunner): WorkerLifecycle {
  const worker = globalThis as { [key: symbol]: WorkerLifecycle | undefined };
  const key = Symbol.for(SHARED_WORKER_KEY);
  return (worker[key] ??= new WorkerLifecycle(moduleGraph(runner)));
}

function moduleGraph(runner: TestRunner): ModuleGraph {
  const graph = (runner as unknown as { moduleRunner?: { evaluatedModules?: Partial<ModuleGraph> } }).moduleRunner?.evaluatedModules;
  if (typeof graph?.getModulesByFile !== 'function' || typeof graph.invalidateModule !== 'function') {
    throw new Error("the unit project's runner found no module graph on Vitest's runner: a Vitest upgrade moved it (sharedWorkerRunner.ts)");
  }
  return graph as ModuleGraph;
}

function isFile(suite: RunnerTestSuite): suite is RunnerTestFile {
  return 'filepath' in suite;
}

/** Adds retirement errors to the file's result, making it a failure. */
function failFile(task: RunnerTestFile, errors: Error[]): void {
  const result = task.result ?? { state: 'fail' as const };
  result.state = 'fail';
  result.errors = [...(result.errors ?? []), ...errors.map((error) => ({ name: error.name, message: error.message, stack: error.stack }))];
  task.result = result;
}

export default class SharedWorkerRunner extends TestRunner {
  // Vitest installs it on every runner, to send task updates to the run.
  declare onTaskUpdate?: VitestTestRunner['onTaskUpdate'];

  /** Opens the file about to be collected: Vitest awaits this, before it
   * creates the file's task (it does not await `onCollectStart`). A file
   * still open failed while loading or was collected without a run, and its
   * result went out already: it retires first, and its result is sent
   * again with the retirement's errors. */
  async onBeforeCollect(paths: string[]): Promise<void> {
    const lifecycle = workerLifecycle(this);
    const retired = await lifecycle.retire();
    if (retired !== null && retired.errors.length > 0) {
      // A file whose tags were refused has no task.
      if (retired.task === null) throw new AggregateError(retired.errors, `${retired.name} left the worker changed`);
      failFile(retired.task, retired.errors);
      await this.onTaskUpdate?.([[retired.task.id, retired.task.result, retired.task.meta]], []);
    }
    if (paths.length !== 1) throw new Error(`the unit project's runner opens one file per collection; Vitest collected ${paths.length} together`);
    lifecycle.open(paths[0]!, posix.relative(this.config.root, paths[0]!));
  }

  async onCollected(files: RunnerTestFile[]): Promise<void> {
    for (const file of files) workerLifecycle(this).collected(file);
  }

  /** A file whose tests are all skipped or todo retires here: none of its
   * code runs after this, and a failed result makes Vitest report it as a
   * file that failed early. Vitest counts it skipped as well, from the mode
   * it collected it in. */
  override async onBeforeRunSuite(suite: RunnerTestSuite): Promise<void> {
    await super.onBeforeRunSuite(suite);
    if (!isFile(suite) || (suite.mode !== 'skip' && suite.mode !== 'todo')) return;
    const retired = await workerLifecycle(this).retire(suite);
    if (retired !== null && retired.errors.length > 0) failFile(suite, retired.errors);
  }

  /** A file that ran retires after its last hook and fixture teardown, and
   * before Vitest publishes its result, so the first result is final. */
  override async onAfterRunSuite(suite: RunnerTestSuite): Promise<void> {
    await super.onAfterRunSuite(suite);
    if (!isFile(suite)) return;
    const retired = await workerLifecycle(this).retire(suite);
    if (retired !== null && retired.errors.length > 0) failFile(suite, retired.errors);
  }
}
