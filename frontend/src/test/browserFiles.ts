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
//     selection, scroll, cookies and storage are cleared; and, once the
//     file's listeners and timers are released, the viewport returns to the
//     page's starting size before the globals are compared;
//   - a file that leaves a global or a DOM prototype member replaced fails.
// A file that failed while loading, or none of whose tests ran, never
// reaches its afterAll: the next file's open retires it, and the next file
// fails with what it did wrong. The page's last such file is never
// retired; no test is left for what it leaves to reach.
import { cleanup } from '@testing-library/svelte';
import { page } from 'vitest/browser';
import { resetRegistry } from './resetRegistry';
import { sharedGlobalChanges, snapshotSharedGlobals, type SharedGlobalsSnapshot } from './sharedGlobals';
import { WorkerBody, clearSiteData, restoreVitest, retireFile, trackedWorkerFiles, type OpenFile, type WorkerFiles } from './sharedWorker';

type Attributes = ReadonlyArray<readonly [string, string]>;

// The open file, with what to fail it with before its own errors: what the
// file before it, which never reached its afterAll, did wrong.
type Open = { readonly file: OpenFile; readonly inherited: Error[]; readonly globals: SharedGlobalsSnapshot; readonly head: ReadonlySet<Node> };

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
  private opened = false;
  // What the page started with, before its first file ran.
  private readonly html = attributesOf(document.documentElement);
  private readonly bodyAttributes = attributesOf(document.body);
  private readonly body = new WorkerBody();
  private readonly viewport = { width: window.innerWidth, height: window.innerHeight };

  constructor() {
    this.files = trackedWorkerFiles({
      setTimeout: this.realSetTimeout,
      clearTimeout: globalThis.clearTimeout.bind(globalThis),
      setInterval: globalThis.setInterval.bind(globalThis),
      clearInterval: globalThis.clearInterval.bind(globalThis),
      requestAnimationFrame: globalThis.requestAnimationFrame.bind(globalThis),
      cancelAnimationFrame: globalThis.cancelAnimationFrame.bind(globalThis),
    });
  }

  /** Opens `name`. A file still open never reached its afterAll: it retires
   * first, and what it did wrong fails `name`. */
  async open(name: string): Promise<void> {
    const before = this.current?.file.name;
    const unretired = before === undefined ? [] : await this.retire();
    // What code installed while no file was open is released at once and
    // reported, and fails no file: the page tracks no file's promises or
    // imports, so a retirement cannot wait for work a file left in flight,
    // as the unit runner waits for its imports, and that work lands at a
    // time no test controls. Before the page's first file, the setup
    // file's imports load the app's stylesheet and fonts: that is the page's.
    const { file, leftovers } = this.files.open(name);
    if (leftovers !== null && this.opened) console.warn(leftovers.message);
    this.opened = true;
    const inherited = unretired.length === 0 ? [] : [new Error(
      `${before}, which ran before ${name} in its page, never reached its afterAll (it failed while loading, or none of its tests ran), and retiring it found:\n${unretired.map((error) => error.message).join('\n')}`,
    )];
    this.current = { file, inherited, globals: snapshotSharedGlobals(), head: new Set(document.head.childNodes) };
  }

  /** Retires the open file and returns what it did wrong. */
  async retire(): Promise<Error[]> {
    const open = this.current;
    if (open === null) return [new Error('browserFiles.ts: no file is open to retire')];
    this.current = null;
    const errors = await retireFile(open.file, this.files, {
      takeUnansweredBindings: () => resetRegistry.takeUnansweredBindings(),
      restoreVitest,
      resetDocument: async () => this.resetDocument(open.head),
      globalChanges: async () => {
        await this.restoreViewport();
        return sharedGlobalChanges(open.globals);
      },
      importBoundMs: 0,
      sleep: (ms, signal) => new Promise((resolve) => {
        const handle = this.realSetTimeout(resolve, ms);
        signal.addEventListener('abort', () => clearTimeout(handle));
      }),
    });
    return [...open.inherited, ...errors];
  }

  private resetDocument(head: ReadonlySet<Node>): void {
    document.getSelection()?.removeAllRanges();
    this.body.empty();
    // A copy: removing from the live list would skip the next node.
    for (const node of Array.from(document.head.childNodes)) {
      if (!head.has(node) && !injectedStylesheet(node)) node.remove();
    }
    restoreAttributes(document.documentElement, this.html);
    restoreAttributes(document.body, this.bodyAttributes);
    clearSiteData();
    window.scrollTo(0, 0);
  }

  // After the file's listeners and timers are released: the restore takes a
  // round trip to the browser, and resizes the page.
  private async restoreViewport(): Promise<void> {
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
