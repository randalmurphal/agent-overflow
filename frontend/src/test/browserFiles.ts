// The file lifecycle of the `browser` project, whose page runs many files
// (isolate: false): each module is evaluated once per page, and the DOM,
// the viewport and Vitest's stubs would otherwise carry from one file to
// the next. setup.browser.ts opens each file before the file's module
// loads and retires it in an afterAll that runs after the file's own
// hooks, with the unit project's retirement (sharedWorker.ts):
//   - Vitest's stubs, mocks and fake timers are restored;
//   - the listeners the file added to `window`, `document` or a media
//     query list, and its pending timers and animation frames, are
//     released; what a module installs while it loads is the page's;
//   - <body> is emptied but for the mask sprites (sharedWorker.ts), which
//     returns the focus to it; <html> and <body> get back the attributes
//     they had when the page started; <head> drops the nodes the file added
//     other than the stylesheets Vite injects for the modules it loaded;
//     selection, scroll and cookies are cleared; and the viewport returns
//     to the page's starting size before the globals are compared;
//   - a file that leaves a global or a DOM prototype member replaced fails.
// A file that failed while loading never reaches its afterAll; the next
// file's open releases what it left.
import { cleanup } from '@testing-library/svelte';
import { vi } from 'vitest';
import { page } from 'vitest/browser';
import { MODULE_LOAD_KEY, WORKER_TIMEOUT_KEY } from './config/sharedWorkerKeys';
import { resetRegistry } from './resetRegistry';
import { sharedGlobalChanges, snapshotSharedGlobals, type SharedGlobalsSnapshot } from './sharedGlobals';
import { WorkerBody, WorkerFiles, retireFile, type OpenFile } from './sharedWorker';

type Attributes = ReadonlyArray<readonly [string, string]>;

type Open = { readonly file: OpenFile; readonly globals: SharedGlobalsSnapshot; readonly head: ReadonlySet<Node> };

const attributesOf = (element: Element): Attributes => element.getAttributeNames().map((name) => [name, element.getAttribute(name) ?? '']);

function restoreAttributes(element: Element, attributes: Attributes): void {
  for (const name of element.getAttributeNames()) element.removeAttribute(name);
  for (const [name, value] of attributes) element.setAttribute(name, value);
}

// A stylesheet Vite injects for a module the page loaded. The module stays
// loaded for the page's later files, so its stylesheet stays too.
const injectedStylesheet = (node: Node): boolean => node instanceof HTMLStyleElement && node.hasAttribute('data-vite-dev-id');

class BrowserFiles {
  private readonly files: WorkerFiles;
  // Bound: Chromium's timer functions refuse any receiver but the window.
  private readonly realSetTimeout = globalThis.setTimeout.bind(globalThis);
  private current: Open | null = null;
  // What the page started with, before its first file ran.
  private readonly html = attributesOf(document.documentElement);
  private readonly bodyAttributes = attributesOf(document.body);
  private readonly body = new WorkerBody();
  private readonly viewport = { width: window.innerWidth, height: window.innerHeight };

  constructor() {
    const files = new WorkerFiles({
      setTimeout: this.realSetTimeout,
      clearTimeout: globalThis.clearTimeout.bind(globalThis),
      setInterval: globalThis.setInterval.bind(globalThis),
      clearInterval: globalThis.clearInterval.bind(globalThis),
      requestAnimationFrame: globalThis.requestAnimationFrame.bind(globalThis),
      cancelAnimationFrame: globalThis.cancelAnimationFrame.bind(globalThis),
    });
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
    worker[Symbol.for(WORKER_TIMEOUT_KEY)] = this.realSetTimeout;
    this.files = files;
  }

  /** Opens `name`; a file still open failed while loading and is released. */
  open(name: string): void {
    if (this.current !== null) this.files.close(this.current.file);
    const { file } = this.files.open(name);
    this.current = { file, globals: snapshotSharedGlobals(), head: new Set(document.head.childNodes) };
  }

  /** Retires the open file and returns what it did wrong. */
  async retire(): Promise<Error[]> {
    const open = this.current;
    if (open === null) return [new Error('browserFiles.ts: no file is open to retire')];
    this.current = null;
    return retireFile(open.file, this.files, {
      takeUnansweredBindings: () => resetRegistry.takeUnansweredBindings(),
      restoreVitest: () => {
        vi.unstubAllGlobals();
        vi.unstubAllEnvs();
        vi.restoreAllMocks();
        vi.clearAllMocks();
        vi.useRealTimers();
      },
      resetDocument: () => this.resetDocument(open.head),
      globalChanges: () => sharedGlobalChanges(open.globals),
      importBoundMs: 0,
      sleep: (ms, signal) => new Promise((resolve) => {
        const handle = this.realSetTimeout(resolve, ms);
        signal.addEventListener('abort', () => clearTimeout(handle));
      }),
    });
  }

  private async resetDocument(head: ReadonlySet<Node>): Promise<void> {
    document.getSelection()?.removeAllRanges();
    this.body.empty();
    // A copy: removing from the live list would skip the next node.
    for (const node of Array.from(document.head.childNodes)) {
      if (!head.has(node) && !injectedStylesheet(node)) node.remove();
    }
    restoreAttributes(document.documentElement, this.html);
    restoreAttributes(document.body, this.bodyAttributes);
    for (const cookie of document.cookie.split(';')) {
      const name = cookie.split('=')[0]?.trim();
      if (name) document.cookie = `${name}=; expires=Thu, 01 Jan 1970 00:00:00 GMT; path=/`;
    }
    window.scrollTo(0, 0);
    const { width, height } = this.viewport;
    if (window.innerWidth !== width || window.innerHeight !== height) await page.viewport(width, height);
  }
}

/** The page's lifecycle, built when the first file's setup loads it. */
export const browserFiles = new BrowserFiles();

// The browser project pre-bundles testing-library, so its module carries no
// registration of its own; its cleanup goes to the registry under the same
// key, once for the page.
resetRegistry.loaded('@testing-library/svelte/src/pure.js', { cleanup }, []);
