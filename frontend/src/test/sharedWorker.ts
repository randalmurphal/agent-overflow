import { vi } from 'vitest';
import { errString } from '../lib/utils/errors';
import { MODULE_LOAD_KEY, WORKER_TIMEOUT_KEY } from './config/sharedWorkerKeys';
// The file lifecycle shared by the projects whose files share a context,
// where each app module is evaluated once (vitest.config.ts): the `unit`
// project's worker, one process and happy-dom window for many files
// (sharedWorkerRunner.ts), and the `browser` project's page
// (browserFiles.ts). Each opens a file before the file's module loads and
// retires it with `retireFile` once the file's last hook has run.
//
// Each open file owns one `OpenFile`: the dynamic imports, listeners and
// timers its code started. A file stays open until its retirement has run
// every step that can run its code, so all of that is its own. Retiring a
// file:
//   - waits, in `unit`, for the dynamic imports the file started to
//     settle, so none of its code evaluates later (the bound fails the file
//     otherwise), and fails the file for one that rejects; the browser page
//     tracks no imports;
//   - restores Vitest's stubs, mocks and fake timers, and resets the
//     document (each lifecycle's own reset: the body but its mask sprites
//     (WorkerBody), focus, selection, attributes, cookies and storage, and
//     the URL in `unit`), until a pass starts no import;
//   - releases the listeners its code added to `window`, `document` or a
//     media query list, and the timers and frames it left pending;
//   - fails the file for a global, a DOM prototype member or a host object
//     property it left replaced (sharedGlobals.ts), compared once nothing
//     of the file can run.
// Every other module stays evaluated for later files: the between-test
// steps (resetRegistry.ts) return its state to what it held after loading,
// and what a module installs while it loads belongs to the worker or page,
// not to the file that first imported it. `unit` also drops the test
// file's own module from the worker's module graph.
//
// Work that outlives a retired file, which none of the above tracks (a
// Node API's callback, a library's own timer, a promise), can still run
// later. A listener, timer or import it installs while no file is open is
// released at once: in `unit` it fails the next file; the browser page
// reports it and fails no file, as it cannot wait for such work. After the
// last file there is no next file, and no test left for it to reach.

const isMaskSprite = (node: Node): node is Element => node instanceof Element && node.hasAttribute('data-mask-sprite');

/**
 * The worker's or page's <body> between files. The hidden mask sprites
 * (utils/maskSprite.ts and the @lucide/svelte patch) belong to modules that
 * stay evaluated, and markup an app cache kept names their masks by id, so
 * emptying the body keeps them, and puts back one a test removed (a test
 * that empties the body itself) unless its module has made another. Of the
 * roots a test removed for one sprite, the last is the one its module holds,
 * with every mask: a module that lost its root builds another with them all.
 */
export class WorkerBody {
  // The last root removed for each sprite, by its marker.
  private readonly removedSprites = new Map<string, Element>();
  private readonly observer = new MutationObserver((records) => this.noteRemoved(records));

  constructor() {
    this.observer.observe(document.body, { childList: true });
  }

  /** Empties the body but for the mask sprites. */
  empty(): void {
    this.noteRemoved(this.observer.takeRecords());
    for (const node of Array.from(document.body.childNodes)) if (!isMaskSprite(node)) node.remove();
    const present = new Set(Array.from(document.body.children, (node) => node.getAttribute('data-mask-sprite')));
    for (const [marker, sprite] of this.removedSprites) {
      if (!sprite.isConnected && !present.has(marker)) document.body.append(sprite);
    }
    this.removedSprites.clear();
    this.observer.takeRecords();
  }

  private noteRemoved(records: MutationRecord[]): void {
    for (const record of records) {
      for (const node of record.removedNodes) if (isMaskSprite(node)) this.removedSprites.set(node.getAttribute('data-mask-sprite') ?? '', node);
    }
  }
}

/**
 * The worker's or page's files over the `real` timers, built before any app
 * module loads: they track what code adds to `window`, `document` and a
 * media query list (happy-dom keeps a window resize listener for each
 * MediaQueryList change listener, out of reach of the window's), and the
 * timers it sets. A module's top level says when it loads, and Svelte's
 * event-slot timer takes the real setTimeout (config/testResetsPlugin.ts).
 */
export function trackedWorkerFiles(real: RealTimers): WorkerFiles {
  const files = new WorkerFiles(real);
  files.trackListeners(window);
  files.trackListeners(document);
  const matchMedia = window.matchMedia;
  window.matchMedia = function (this: Window, query: string): MediaQueryList {
    const list = matchMedia.call(this, query);
    files.trackListeners(list);
    return list;
  };
  files.trackTimers(globalThis);
  const worker = globalThis as { [key: symbol]: unknown };
  worker[Symbol.for(MODULE_LOAD_KEY)] = (loading: boolean) => files.moduleLoading(loading);
  worker[Symbol.for(WORKER_TIMEOUT_KEY)] = real.setTimeout;
  return files;
}

/** Restores Vitest's own per-file state: stubs, mocks and fake timers.
 * Vitest holds every mock that recorded a call, with its arguments, until
 * it is cleared. */
export function restoreVitest(): void {
  vi.unstubAllGlobals();
  vi.unstubAllEnvs();
  vi.restoreAllMocks();
  vi.clearAllMocks();
  vi.useRealTimers();
}

/** Clears the cookies and storage a file left. */
export function clearSiteData(): void {
  for (const cookie of document.cookie.split(';')) {
    const name = cookie.split('=')[0]?.trim();
    if (name) document.cookie = `${name}=; expires=Thu, 01 Jan 1970 00:00:00 GMT; path=/`;
  }
  localStorage.clear();
  sessionStorage.clear();
}

/** What retiring a file needs besides the file; the runner passes the
 * worker's own. */
export type Retirement = {
  /** Binding calls with no mock since the last check (resetRegistry.ts). */
  takeUnansweredBindings(): string[];
  /** Vitest's own per-file state: stubs, mocks, fake timers. */
  restoreVitest(): void;
  resetDocument(): Promise<void>;
  /** Resets registered stores and binding mocks so files with skipped tests,
   * failed loads, or throwing afterEach hooks do not leak into the next file. */
  resetModules?: () => Promise<Error[]>;
  /** Optional post-close cleanup run after timers and listeners are released
   * and before shared globals are compared (for example, viewport restore). */
  afterClose?: () => Promise<void>;
  /** The globals the file left changed, once its listeners and timers are
   * released, so nothing of the file runs while they are compared. */
  globalChanges(): string[];
  /** How long the file's imports may take to settle, in all. */
  readonly importBoundMs?: number;
  /** Resolves after `ms` on a timer no file owns; `signal` cancels it. */
  sleep?: (ms: number, signal: AbortSignal) => Promise<void>;
};

const BOUND = Symbol('bound');

/** Retires `file` and returns what it did wrong; the caller fails the file
 * with them. The file stays open, so what its imports and its teardown
 * install is its own, until nothing it started is left to run. */
export async function retireFile(file: OpenFile, files: WorkerFiles, retirement: Retirement): Promise<Error[]> {
  const errors: Error[] = [];
  const cancel = new AbortController();
  let bound: Promise<typeof BOUND | null> | null = null;
  // Created when the file first has an import in flight, so a file with
  // none starts no timer, and cancelled once the file is retired.
  const startBound = () => {
    if (retirement.sleep === undefined) return new Promise<null>(() => {});
    return (bound ??= retirement.sleep(retirement.importBoundMs ?? 0, cancel.signal).then(
      () => BOUND,
      (error: unknown) => {
        if (cancel.signal.aborted) return null;
        throw error;
      },
    ));
  };
  let gaveUp = false;
  try {
    do {
      if (!(await file.drain(startBound))) gaveUp = true;
      // Stubs and spies taken over fake timers come off before the timers do.
      retirement.restoreVitest();
      await retirement.resetDocument();
      if (retirement.resetModules !== undefined) {
        errors.push(...(await retirement.resetModules()));
      }
    } while (!gaveUp && file.hasUndrained());
  } finally {
    cancel.abort();
    files.close(file);
  }
  if (gaveUp) {
    errors.push(new Error(
      `${file.name} left dynamic imports in flight ${retirement.importBoundMs ?? 0}ms after its last test: ${file.inFlight().join('; ')}. ` +
      'Await the import, or the condition that waits for it, in the test that starts it.',
    ));
  }
  for (const rejection of file.takeRejections()) {
    errors.push(new Error(
      `${file.name} started a dynamic import that rejected after its last test: ${rejection}. Await the import in the test that starts it.`,
    ));
  }
  const calls = retirement.takeUnansweredBindings();
  if (calls.length > 0) {
    errors.push(new Error(
      `${calls.length} binding call${calls.length === 1 ? '' : 's'} had no mock installed:\n  ${calls.join('\n  ')}\n` +
      'Install an answer with setBindingMock in the test.',
    ));
  }
  await retirement.afterClose?.();
  const changes = retirement.globalChanges();
  if (changes.length > 0) {
    errors.push(new Error(
      `${file.name} left shared globals changed for the next file in its worker; restore them in afterEach or afterAll, or use vi.stubGlobal: ${changes.join('; ')}`,
    ));
  }
  return errors;
}

// This module's path as stack frames name it.
const THIS_FILE = decodeURIComponent(new URL(import.meta.url).pathname);

type Timer = ReturnType<typeof setTimeout> | ReturnType<typeof setImmediate> | number;
type TimerKind = 'timeout' | 'interval' | 'immediate' | 'frame';

/** The host's own timer functions. A browser has no immediates; only the
 * browser project charges animation frames to a file. */
type RealTimers = {
  readonly setTimeout: typeof setTimeout;
  readonly clearTimeout: typeof clearTimeout;
  readonly setInterval: typeof setInterval;
  readonly clearInterval: typeof clearInterval;
  readonly setImmediate?: typeof setImmediate;
  readonly clearImmediate?: typeof clearImmediate;
  readonly requestAnimationFrame?: typeof requestAnimationFrame;
  readonly cancelAnimationFrame?: typeof cancelAnimationFrame;
};

type ListenerEntry = { readonly target: EventTarget; readonly type: string; readonly capture: boolean };

type StartedImport = {
  readonly promise: Promise<unknown>;
  readonly label: string;
  /** Started once the file's retirement had begun. */
  readonly late: boolean;
};

function captureOf(options: boolean | EventListenerOptions | undefined): boolean {
  return typeof options === 'boolean' ? options : options?.capture === true;
}


/** One file's state: what its code installed and imported while it was
 * open. A retirement holds only its own file's. */
export class OpenFile {
  readonly listeners = new Map<EventListenerOrEventListenerObject, ListenerEntry[]>();
  readonly timers = new Map<Timer, TimerKind>();
  private started: StartedImport[] = [];
  private readonly pending = new Set<StartedImport>();
  private readonly rejections: string[] = [];
  private retiring = false;

  constructor(readonly name: string) {}

  track(promise: Promise<unknown>, label: string): void {
    this.started.push({ promise, label, late: this.retiring });
  }

  hasUndrained(): boolean {
    return this.started.length > 0;
  }

  /** Waits for every import the file started and the imports those start,
   * or for the bound `startBound` starts; false when the bound came first.
   *
   * No handler is attached to an import until here, so one that rejects
   * while the file's tests run reaches its caller, and is reported unhandled
   * if no caller handles it, exactly as without tracking. Attaching one
   * marks the import handled, and nothing tells whether another handler
   * exists, so an import that rejects from here on fails the file. One that
   * had already rejected was reported then. */
  async drain(startBound: () => Promise<typeof BOUND | null>): Promise<boolean> {
    this.retiring = true;
    while (this.started.length > 0) {
      const batch = this.started.splice(0);
      // A settled promise's handlers are queued as they are attached, ahead
      // of the job queued after them: what settles after that job settled
      // during retirement.
      let attaching = true;
      const settled = Promise.all(batch.map((entry) => {
        this.pending.add(entry);
        return entry.promise.then(
          () => {
            this.pending.delete(entry);
          },
          (error: unknown) => {
            this.pending.delete(entry);
            if (!attaching || entry.late) this.rejections.push(`${entry.label}: ${errString(error)}`);
          },
        );
      }));
      await new Promise<void>((attached) => queueMicrotask(() => {
        attaching = false;
        attached();
      }));
      if (this.pending.size > 0 && (await Promise.race([settled, startBound()])) === BOUND) return false;
      await settled;
    }
    return true;
  }

  /** The imports still in flight, for the bound's message. */
  inFlight(): string[] {
    return [...this.pending].map(({ label }) => label);
  }

  takeRejections(): string[] {
    return this.rejections.splice(0);
  }
}

// Svelte's delegated event handler. A mount adds it to `document` once
// per event name and keeps a count across mounts in the Svelte runtime,
// which outlives the file, so the worker owns it: releasing it with a file
// would leave a later mount counting a listener that is gone.
const SVELTE_DELEGATE = 'handle_event_propagation';

function workerOwnedListener(listener: EventListenerOrEventListenerObject): boolean {
  return typeof listener === 'function' && listener.name === SVELTE_DELEGATE;
}

/** The worker's wrappers around listener methods, timer functions and
 * dynamic imports, and the one file open, which each call is charged to.
 * What a module installs while its top level runs (`moduleLoading`) is the
 * worker's: the module is evaluated once per worker and never runs that
 * code again. */
export class WorkerFiles {
  private current: OpenFile | null = null;
  private loading = false;
  private loads = 0;
  private retired = 'no file';
  private leftovers: string[] = [];
  private readonly real: RealTimers;

  constructor(real: RealTimers) {
    this.real = real;
  }

  /** Opens `file`, with the error to fail it with when something was
   * installed while no file was open: that was released at once, and this
   * is the next file. */
  open(name: string): { readonly file: OpenFile; readonly leftovers: Error | null } {
    const file = new OpenFile(name);
    this.current = file;
    // A module whose top level threw never reported its end.
    this.loading = false;
    const leftovers = this.leftovers;
    this.leftovers = [];
    if (leftovers.length === 0) return { file, leftovers: null };
    return {
      file,
      leftovers: new Error(
        `after ${this.retired} retired and before ${name} started, code installed ${leftovers.length === 1 ? 'a resource' : `${leftovers.length} resources`}, released at once:\n${leftovers.join('\n')}`,
      ),
    };
  }

  /** Releases `file`'s listeners and timers and closes it. */
  close(file: OpenFile): void {
    if (this.current === file) this.current = null;
    this.retired = file.name;
    for (const [handle, kind] of file.timers) this.clear(handle, kind);
    file.timers.clear();
    for (const [listener, entries] of file.listeners) {
      for (const { target, type, capture } of entries) target.removeEventListener(type, listener, capture);
    }
    file.listeners.clear();
  }

  /** Whether a source module's top level is running, as the test
   * transform reports it (config/testResetsPlugin.ts). Only its synchronous
   * part: a top-level `await` lets other code run, and what the module
   * installs after one is the open file's. */
  moduleLoading(loading: boolean): void {
    this.loading = loading;
    if (!loading) return;
    const load = ++this.loads;
    void Promise.resolve().then(() => {
      if (this.loads === load) this.loading = false;
    });
  }

  /** Charges a dynamic import to the open file; hands back the same
   * promise. */
  track<T>(promise: Promise<T>, label: string): Promise<T> {
    if (this.current !== null) this.current.track(promise, label);
    else this.leftover(`a dynamic import, ${label}`);
    return promise;
  }

  private clear(handle: Timer, kind: TimerKind): void {
    if (kind === 'timeout') this.real.clearTimeout(handle as ReturnType<typeof setTimeout>);
    else if (kind === 'interval') this.real.clearInterval(handle as ReturnType<typeof setInterval>);
    else if (kind === 'immediate') this.real.clearImmediate?.(handle as ReturnType<typeof setImmediate>);
    else this.real.cancelAnimationFrame?.(handle as number);
  }

  /** Records `what`, installed while no file is open, for the next file.
   * Vitest's own timers are not wrapped: it took them before this module
   * loaded. */
  private leftover(what: string): void {
    // The installing code's frames, without this module's wrappers.
    const frames = (new Error().stack ?? '').split('\n').slice(1).filter((frame) => !frame.includes(`${THIS_FILE}:`));
    const where = frames.length > 0 ? frames.slice(0, 5).join('\n') : '    (no stack)';
    this.leftovers.push(`  ${what}, installed at\n${where}`);
  }

  /** The file the timer is charged to, or null when it was released. */
  private addTimer(handle: Timer, kind: TimerKind): OpenFile | null {
    if (this.loading) return null;
    if (this.current !== null) {
      this.current.timers.set(handle, kind);
      return this.current;
    }
    this.clear(handle, kind);
    this.leftover(`a pending ${kind}`);
    return null;
  }

  private deleteTimer(handle: unknown): void {
    this.current?.timers.delete(handle as Timer);
  }

  private listenerAdded(target: EventTarget, type: string, listener: EventListenerOrEventListenerObject, options: boolean | AddEventListenerOptions | undefined, remove: EventTarget['removeEventListener']): void {
    if (this.loading || workerOwnedListener(listener)) return;
    const file = this.current;
    if (file === null) {
      remove.call(target, type, listener, options);
      this.leftover(`a '${type}' listener`);
      return;
    }
    const entries = file.listeners.get(listener) ?? [];
    entries.push({ target, type, capture: captureOf(options) });
    file.listeners.set(listener, entries);
  }

  private listenerRemoved(target: EventTarget, type: string, listener: EventListenerOrEventListenerObject, options: boolean | EventListenerOptions | undefined): void {
    const file = this.current;
    const entries = file?.listeners.get(listener);
    if (file === null || entries === undefined) return;
    const capture = captureOf(options);
    const index = entries.findIndex((entry) => entry.target === target && entry.type === type && entry.capture === capture);
    if (index >= 0) entries.splice(index, 1);
    if (entries.length === 0) file.listeners.delete(listener);
  }

  /** Wraps `target`'s listener methods. */
  trackListeners(target: EventTarget): void {
    const add = target.addEventListener;
    const remove = target.removeEventListener;
    const added = this.listenerAdded.bind(this);
    const removed = this.listenerRemoved.bind(this);
    Object.defineProperty(target, 'addEventListener', {
      configurable: true,
      writable: true,
      value: function addEventListener(this: EventTarget, type: string, listener: EventListenerOrEventListenerObject | null, options?: boolean | AddEventListenerOptions): void {
        add.call(this, type, listener, options);
        if (listener !== null) added(this, type, listener, options, remove);
      },
    });
    Object.defineProperty(target, 'removeEventListener', {
      configurable: true,
      writable: true,
      value: function removeEventListener(this: EventTarget, type: string, listener: EventListenerOrEventListenerObject | null, options?: boolean | EventListenerOptions): void {
        remove.call(this, type, listener, options);
        if (listener !== null) removed(this, type, listener, options);
      },
    });
  }

  /** Wraps `host`'s timer functions. */
  trackTimers(host: typeof globalThis): void {
    const { real } = this;
    const added = this.addTimer.bind(this);
    const deleted = this.deleteTimer.bind(this);
    host.setTimeout = function setTimeout(callback: unknown, delay?: number, ...args: unknown[]) {
      if (typeof callback !== 'function') return real.setTimeout(callback as () => void, delay);
      let owner: OpenFile | null = null;
      const handle = real.setTimeout(() => {
        owner?.timers.delete(handle);
        callback(...args);
      }, delay);
      owner = added(handle, 'timeout');
      return handle;
    } as typeof globalThis.setTimeout;
    host.setInterval = function setInterval(callback: unknown, delay?: number, ...args: unknown[]) {
      const handle = real.setInterval(callback as (...a: unknown[]) => void, delay, ...args);
      added(handle, 'interval');
      return handle;
    } as typeof globalThis.setInterval;
    const { setImmediate: realSetImmediate, clearImmediate: realClearImmediate } = real;
    if (realSetImmediate !== undefined && realClearImmediate !== undefined) {
      host.setImmediate = function setImmediate(callback: (...a: unknown[]) => void, ...args: unknown[]) {
        let owner: OpenFile | null = null;
        const handle = realSetImmediate(() => {
          owner?.timers.delete(handle);
          callback(...args);
        });
        owner = added(handle, 'immediate');
        return handle;
      } as typeof globalThis.setImmediate;
      host.clearImmediate = function clearImmediate(handle) {
        deleted(handle);
        realClearImmediate(handle);
      } as typeof globalThis.clearImmediate;
    }
    const { requestAnimationFrame: realFrame, cancelAnimationFrame: realCancelFrame } = real;
    if (realFrame !== undefined && realCancelFrame !== undefined) {
      host.requestAnimationFrame = function requestAnimationFrame(callback: FrameRequestCallback): number {
        let owner: OpenFile | null = null;
        const handle = realFrame((time) => {
          owner?.timers.delete(handle);
          callback(time);
        });
        owner = added(handle, 'frame');
        return handle;
      };
      host.cancelAnimationFrame = function cancelAnimationFrame(handle: number): void {
        deleted(handle);
        realCancelFrame(handle);
      };
    }
    host.clearTimeout = function clearTimeout(handle) {
      deleted(handle);
      real.clearTimeout(handle);
    } as typeof globalThis.clearTimeout;
    host.clearInterval = function clearInterval(handle) {
      deleted(handle);
      real.clearInterval(handle);
    } as typeof globalThis.clearInterval;
  }
}
