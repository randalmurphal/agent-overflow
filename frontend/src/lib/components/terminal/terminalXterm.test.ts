import { beforeEach, describe, expect, it, vi } from 'vitest';
import { buildTerminal } from './terminalXterm';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { resetRunMode, setRunMode } from '../../../test/runMode';

const mocks = vi.hoisted(() => {
  const linkHandlers: Array<((event: MouseEvent, uri: string) => void) | undefined> = [];
  const webglInstances: FakeWebglAddon[] = [];
  const webglEvents: string[] = [];
  let sharedAtlasCanvas: HTMLCanvasElement | null = null;
  let webglThrows = false;

  class FakeWebglAddon {
    textureAtlas: HTMLCanvasElement | undefined;
    contextLossListeners: Array<() => void> = [];
    changeAtlasListeners: Array<(canvas: HTMLCanvasElement) => void> = [];
    addAtlasListeners: Array<(canvas: HTMLCanvasElement) => void> = [];
    removeAtlasListeners: Array<(canvas: HTMLCanvasElement) => void> = [];
    disposed = false;
    terminal: FakeTerminal | null = null;
    webglCanvas: HTMLCanvasElement | null = null;
    linkCanvas: HTMLCanvasElement | null = null;
    loseContext = vi.fn(() => {
      webglEvents.push('loseContext');
    });
    constructor() {
      if (webglThrows) throw new Error('webgl2 unavailable');
      webglInstances.push(this);
    }
    activate(terminal: FakeTerminal): void {
      this.terminal = terminal;
      const el = terminal.element;
      if (el) {
        const doc = el.ownerDocument;
        const linkCanvas = doc.createElement('canvas');
        linkCanvas.className = 'xterm-link-layer';
        linkCanvas.width = 980;
        linkCanvas.height = 240;
        const canvas = doc.createElement('canvas');
        canvas.width = 980;
        canvas.height = 240;
        const loseContext = this.loseContext;
        (canvas as unknown as { getContext: (id: string) => unknown }).getContext = (id: string) =>
          id === 'webgl2'
            ? { getExtension: (name: string) => (name === 'WEBGL_lose_context' ? { loseContext } : null) }
            : null;
        el.appendChild(linkCanvas);
        el.appendChild(canvas);
        this.linkCanvas = linkCanvas;
        this.webglCanvas = canvas;
        if (sharedAtlasCanvas) {
          this.textureAtlas = sharedAtlasCanvas;
        } else {
          const atlas = doc.createElement('canvas');
          atlas.width = 512;
          atlas.height = 512;
          this.textureAtlas = atlas;
        }
      }
    }
    onContextLoss(listener: () => void): { dispose(): void } {
      this.contextLossListeners.push(listener);
      return { dispose: () => {} };
    }
    onChangeTextureAtlas(listener: (canvas: HTMLCanvasElement) => void): { dispose(): void } {
      this.changeAtlasListeners.push(listener);
      return { dispose: () => {} };
    }
    onAddTextureAtlasCanvas(listener: (canvas: HTMLCanvasElement) => void): { dispose(): void } {
      this.addAtlasListeners.push(listener);
      return { dispose: () => {} };
    }
    onRemoveTextureAtlasCanvas(listener: (canvas: HTMLCanvasElement) => void): { dispose(): void } {
      this.removeAtlasListeners.push(listener);
      return { dispose: () => {} };
    }
    fireChangeTextureAtlas(canvas: HTMLCanvasElement): void {
      this.textureAtlas = canvas;
      for (const listener of Array.from(this.changeAtlasListeners)) listener(canvas);
    }
    fireAddTextureAtlasCanvas(canvas: HTMLCanvasElement): void {
      for (const listener of Array.from(this.addAtlasListeners)) listener(canvas);
    }
    fireContextLoss(): void {
      for (const listener of Array.from(this.contextLossListeners)) listener();
    }
    canvasWidthAtDispose: number | null = null;
    canvasAttachedAtDispose = false;
    dispose(): void {
      this.disposed = true;
      this.canvasWidthAtDispose = this.webglCanvas?.width ?? null;
      this.canvasAttachedAtDispose = Boolean(this.webglCanvas?.isConnected);
      webglEvents.push('addon.dispose');
      this.webglCanvas?.remove();
      this.linkCanvas?.remove();
    }
  }

  class FakeTerminal {
    unicode = { activeVersion: '6' };
    element: HTMLDivElement | undefined;
    rows = 24;
    cols = 80;
    // The buffer events a test fires, and what clear() and reset() did.
    writeParsed: Array<() => void> = [];
    resized: Array<() => void> = [];
    calls: string[] = [];
    loadAddon(addon: unknown): void {
      if (addon instanceof FakeWebglAddon) addon.activate(this);
    }
    open(host?: HTMLElement): void {
      if (!host) return;
      const el = host.ownerDocument.createElement('div');
      el.className = 'xterm';
      host.appendChild(el);
      this.element = el;
    }
    attachCustomKeyEventHandler(): void {}
    attachCustomWheelEventHandler(): void {}
    onWriteParsed(listener: () => void): void {
      this.writeParsed.push(listener);
    }
    onResize(listener: () => void): void {
      this.resized.push(listener);
    }
    clear(): void {
      this.calls.push('clear');
    }
    reset(): void {
      this.calls.push('reset');
    }
    refresh(): void {
      this.calls.push('refresh');
    }
    dispose(): void {
      this.calls.push('dispose');
    }
  }

  return {
    linkHandlers,
    webglInstances,
    webglEvents,
    setSharedAtlasCanvas: (canvas: HTMLCanvasElement | null) => {
      sharedAtlasCanvas = canvas;
    },
    setWebglThrows: (value: boolean) => {
      webglThrows = value;
    },
    FakeTerminal,
    FakeWebglAddon,
    FakeWebLinksAddon: class {
      constructor(handler?: (event: MouseEvent, uri: string) => void) {
        linkHandlers.push(handler);
      }
    },
  };
});

vi.mock('@xterm/xterm', () => ({ Terminal: mocks.FakeTerminal }));
vi.mock('@xterm/addon-fit', () => ({ FitAddon: class { fit(): void {} } }));
vi.mock('@xterm/addon-unicode11', () => ({ Unicode11Addon: class {} }));
vi.mock('@xterm/addon-web-links', () => ({ WebLinksAddon: mocks.FakeWebLinksAddon }));
vi.mock('@xterm/addon-webgl', () => ({
  WebglAddon: mocks.FakeWebglAddon,
}));
vi.mock('../../stores/keybindings.svelte', () => ({
  eventEscapesTerminalToCommand: vi.fn(() => false),
}));
vi.mock('../../utils/clipboard', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../utils/clipboard')>()),
  copyToClipboard: vi.fn(async () => true),
}));
vi.mock('../../stores/toast.svelte', () => ({ addToast: vi.fn(), addErrorToast: vi.fn() }));

function buildAndTakeLinkHandler(): (event: MouseEvent, uri: string) => void {
  mocks.linkHandlers.length = 0;
  const built = buildTerminal(document.createElement('div'), { onInput: () => {} });
  const handler = mocks.linkHandlers.at(-1);
  built.dispose();
  expect(handler).toBeTypeOf('function');
  return handler!;
}

// A dev server started in the terminal prints its URL into the buffer, so
// xterm's link provider IS this surface's open-in-browser affordance. It
// must not fall back to WebLinksAddon's default window.open handler: that
// bypasses internal/externalurl and loses the WSL → Windows bridge.
describe('buildTerminal web links', () => {
  beforeEach(() => {
    resetRunMode();
  });

  it.each([
    ['routes a clicked link through the OpenExternalURL binding', 'http://localhost:5173/'],
    ['routes non-loopback links through the same wrapper', 'https://svelte.dev/docs'],
  ])('%s', async (_name, url) => {
    const open = setBindingMock('OpenExternalURL', vi.fn(async () => undefined));

    buildAndTakeLinkHandler()(new MouseEvent('click'), url);

    await vi.waitFor(() => expect(open).toHaveBeenCalledWith(url));
  });

  it('uses window.open instead of the binding in a remote client session', async () => {
    setRunMode('client');
    const open = setBindingMock('OpenExternalURL', vi.fn(async () => undefined));
    const windowOpen = vi.fn();
    const originalOpen = window.open;
    window.open = windowOpen as typeof window.open;

    try {
      buildAndTakeLinkHandler()(new MouseEvent('click'), 'http://localhost:5173/');

      await vi.waitFor(() =>
        expect(windowOpen).toHaveBeenCalledWith(
          'http://localhost:5173/',
          '_blank',
          'noopener,noreferrer',
        ),
      );
      expect(open).not.toHaveBeenCalled();
    } finally {
      window.open = originalOpen;
      resetRunMode();
    }
  });
});

// One notification of every buffer change, whoever makes it. Writes carry a
// full reset, the alternate screen and scrollback trimming; the browser test
// (terminalFind.browser.test.ts) runs each against a real xterm.
describe('buildTerminal onBufferChange', () => {
  type Fake = InstanceType<typeof mocks.FakeTerminal>;

  it('fires after parsed writes, resizes, clear() and reset(), until disposed', () => {
    const built = buildTerminal(document.createElement('div'), { onInput: () => {} });
    const fake = built.term as unknown as Fake;
    const seen: string[] = [];
    let cause = '';
    const subscription = built.onBufferChange(() => seen.push(cause));

    cause = 'write';
    for (const listener of fake.writeParsed) listener();
    cause = 'resize';
    for (const listener of fake.resized) listener();
    cause = 'clear';
    built.term.clear();
    cause = 'reset';
    built.term.reset();
    expect(seen).toEqual(['write', 'resize', 'clear', 'reset']);
    // The wrapped calls still do their own work.
    expect(fake.calls).toEqual(['clear', 'reset']);

    subscription.dispose();
    built.term.clear();
    expect(seen).toHaveLength(4);
    built.dispose();
  });
});

describe('buildTerminal WebGL2 release, restore, atlas refcounting and visibility', () => {
  beforeEach(() => {
    mocks.webglInstances.length = 0;
    mocks.webglEvents.length = 0;
    mocks.setSharedAtlasCanvas(null);
    mocks.setWebglThrows(false);
  });

  it('zeroes WebGL canvas while attached, disposes WebglAddon, then loses context', () => {
    const mount = document.createElement('div');
    document.body.appendChild(mount);
    const built = buildTerminal(mount, { onInput: () => {} });
    const first = mocks.webglInstances.at(-1)!;
    expect(built.hasWebgl).toBe(true);
    expect(built.canRestoreWebgl).toBe(true);
    expect(first.webglCanvas?.width).toBe(980);
    expect(first.linkCanvas?.width).toBe(980);
    expect(first.textureAtlas?.width).toBe(512);

    built.releaseWebgl();
    expect(mocks.webglEvents).toEqual(['addon.dispose', 'loseContext']);
    expect(first.canvasWidthAtDispose).toBe(0);
    expect(first.canvasAttachedAtDispose).toBe(true);
    expect(first.disposed).toBe(true);
    expect(first.loseContext).toHaveBeenCalledOnce();
    expect(first.webglCanvas?.width).toBe(0);
    expect(first.webglCanvas?.height).toBe(0);
    expect(first.linkCanvas?.width).toBe(0);
    expect(first.linkCanvas?.height).toBe(0);
    expect(first.textureAtlas?.width).toBe(0);
    expect(first.textureAtlas?.height).toBe(0);
    expect(built.hasWebgl).toBe(false);
    expect(built.canRestoreWebgl).toBe(true);

    // Restoring re-attaches a fresh WebglAddon and refreshes the viewport.
    expect(built.restoreWebgl()).toBe(true);
    expect(built.hasWebgl).toBe(true);
    expect(mocks.webglInstances).toHaveLength(2);

    const second = mocks.webglInstances.at(-1)!;
    built.dispose();
    expect(second.canvasWidthAtDispose).toBe(0);
    expect(second.canvasAttachedAtDispose).toBe(true);
    expect(built.hasWebgl).toBe(false);
    expect(built.canRestoreWebgl).toBe(false);
    mount.remove();
  });

  it('preserves shared multi-page TextureAtlas canvases until the last WebGL terminal releases', () => {
    const page0 = document.createElement('canvas');
    page0.width = 512;
    page0.height = 512;
    const page1 = document.createElement('canvas');
    page1.width = 512;
    page1.height = 512;
    mocks.setSharedAtlasCanvas(page0);

    const a = buildTerminal(document.createElement('div'), { onInput: () => {} });
    // Page 1 is added while only terminal A is open; xterm never replays
    // onAddTextureAtlasCanvas(page1) to terminal B when B joins the shared atlas.
    mocks.webglInstances[0]!.fireAddTextureAtlasCanvas(page1);
    const b = buildTerminal(document.createElement('div'), { onInput: () => {} });

    a.releaseWebgl();
    expect(page0.width).toBe(512);
    expect(page0.height).toBe(512);
    expect(page1.width).toBe(512);
    expect(page1.height).toBe(512);

    b.releaseWebgl();
    expect(page0.width).toBe(0);
    expect(page0.height).toBe(0);
    expect(page1.width).toBe(0);
    expect(page1.height).toBe(0);

    a.dispose();
    b.dispose();
  });

  it('tracks onChangeTextureAtlas swaps without zeroing an atlas while another terminal has WebGL', () => {
    const oldPage0 = document.createElement('canvas');
    oldPage0.width = 512;
    oldPage0.height = 512;
    const oldPage1 = document.createElement('canvas');
    oldPage1.width = 512;
    oldPage1.height = 512;
    const newPage0 = document.createElement('canvas');
    newPage0.width = 512;
    newPage0.height = 512;
    mocks.setSharedAtlasCanvas(oldPage0);

    // Sole terminal: atlas swap immediately zeroes replaced pages.
    const sole = buildTerminal(document.createElement('div'), { onInput: () => {} });
    mocks.webglInstances[0]!.fireAddTextureAtlasCanvas(oldPage1);
    mocks.webglInstances[0]!.fireChangeTextureAtlas(newPage0);
    expect(oldPage0.width).toBe(0);
    expect(oldPage1.width).toBe(0);
    expect(newPage0.width).toBe(512);
    sole.dispose();
    expect(newPage0.width).toBe(0);

    // Two live terminals: swapping atlas on A does not corrupt B's old atlas.
    const sharedOld = document.createElement('canvas');
    sharedOld.width = 512;
    sharedOld.height = 512;
    const nextA = document.createElement('canvas');
    nextA.width = 512;
    nextA.height = 512;
    mocks.setSharedAtlasCanvas(sharedOld);
    const a = buildTerminal(document.createElement('div'), { onInput: () => {} });
    const b = buildTerminal(document.createElement('div'), { onInput: () => {} });
    mocks.webglInstances.at(-2)!.fireChangeTextureAtlas(nextA);
    expect(sharedOld.width).toBe(512);
    expect(nextA.width).toBe(512);
    a.dispose();
    expect(sharedOld.width).toBe(512);
    b.dispose();
    expect(sharedOld.width).toBe(0);
    expect(nextA.width).toBe(0);
  });

  it('releases WebGL2 when the page hides and restores it when the page becomes visible again', () => {
    let hidden = false;
    const visibility = vi.spyOn(document, 'hidden', 'get').mockImplementation(() => hidden);
    const built = buildTerminal(document.createElement('div'), { onInput: () => {} });
    try {
      expect(built.hasWebgl).toBe(true);
      const first = mocks.webglInstances[0]!;

      hidden = true;
      document.dispatchEvent(new Event('visibilitychange'));
      expect(built.hasWebgl).toBe(false);
      expect(built.canRestoreWebgl).toBe(true);
      expect(first.disposed).toBe(true);
      expect(first.loseContext).toHaveBeenCalledOnce();

      // Restoring while still hidden is a no-op so GPU contexts are not rebuilt off-screen.
      expect(built.restoreWebgl()).toBe(false);
      expect(mocks.webglInstances).toHaveLength(1);

      hidden = false;
      document.dispatchEvent(new Event('visibilitychange'));
      expect(built.hasWebgl).toBe(true);
      expect(mocks.webglInstances).toHaveLength(2);

      // After dispose, visibility events do not re-attach WebGL.
      built.dispose();
      hidden = true;
      document.dispatchEvent(new Event('visibilitychange'));
      hidden = false;
      document.dispatchEvent(new Event('visibilitychange'));
      expect(mocks.webglInstances).toHaveLength(2);
    } finally {
      built.dispose();
      visibility.mockRestore();
    }
  });

  it('marks WebGL non-restorable after genuine GPU context loss', () => {
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const built = buildTerminal(document.createElement('div'), { onInput: () => {} });
    try {
      mocks.webglInstances[0]!.fireContextLoss();
      expect(built.hasWebgl).toBe(false);
      expect(built.canRestoreWebgl).toBe(false);
      expect(built.restoreWebgl()).toBe(false);
      expect(mocks.webglInstances).toHaveLength(1);
    } finally {
      built.dispose();
      warn.mockRestore();
    }
  });
});
