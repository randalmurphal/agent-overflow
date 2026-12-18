// Real-Chromium WebGL2 lifecycle checks against buildTerminal + @xterm/addon-webgl:
// park -> reattach, repeated collapse/reopen cycles, page hide/show, and two live
// terminals sharing a multi-page TextureAtlas when the first terminal collapses.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import '../../../app.css';
import { applyThemeClass } from '../../utils/theme';
import { applyTheme } from '../../theme/themeApply.svelte';
import { resetXtermThemeCache } from './terminalTheme';
import { buildTerminal, type BuiltTerminal } from './terminalXterm';
import { parkWarmTerminal, takeWarmTerminal } from './terminalWarmPool';

let priorClass = '';
const mounts: HTMLDivElement[] = [];
const builtTerminals: BuiltTerminal[] = [];

function createMount(): HTMLDivElement {
  const mount = document.createElement('div');
  mount.style.cssText = 'position:fixed;left:0;top:0;width:640px;height:240px;';
  document.body.appendChild(mount);
  mounts.push(mount);
  return mount;
}

function write(built: BuiltTerminal, data: string): Promise<void> {
  return new Promise((resolve) => built.term.write(data, resolve));
}

async function frames(count = 2): Promise<void> {
  for (let i = 0; i < count; i += 1) {
    await new Promise((resolve) => requestAnimationFrame(() => resolve(null)));
  }
}

function findWebglCanvas(mount: HTMLElement): { canvas: HTMLCanvasElement; gl: WebGL2RenderingContext } | null {
  for (const canvas of mount.querySelectorAll('canvas')) {
    if (canvas.classList.contains('xterm-link-layer')) continue;
    const gl = canvas.getContext('webgl2');
    if (gl) return { canvas, gl };
  }
  return null;
}

/** Write batches of distinct ANSI RGB-colored glyphs, yielding two rAFs per
 * batch so xterm rasterizes every visible viewport into its TextureAtlas and
 * allocates multiple 512x512 atlas pages (`pages.length >= 2`). */
async function populateMultiPageAtlas(built: BuiltTerminal, batchOffset = 0): Promise<void> {
  const chars = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789@#%&*+=~▀▄█▌▐';
  const rowsPerBatch = Math.max(10, built.term.rows - 1);
  for (let batch = 0; batch < 5; batch += 1) {
    const lines: string[] = [];
    for (let r = 0; r < rowsPerBatch; r += 1) {
      const seed = (batch + batchOffset) * 31 + r * 7;
      const style = (batch + r) % 2 === 0 ? '1;' : '3;';
      const line = Array.from(chars.slice(0, Math.min(chars.length, built.term.cols - 1)), (ch, c) => {
        const red = (seed * 13 + c * 17) & 0xff;
        const green = (seed * 29 + c * 5) & 0xff;
        const blue = (seed * 43 + c * 11) & 0xff;
        return `\x1b[${style}38;2;${red};${green};${blue}m${ch}`;
      }).join('');
      lines.push(line + '\x1b[0m');
    }
    await write(built, '\x1b[H\x1b[2J' + lines.join('\r\n'));
    await frames(2);
  }
}

/** Read xterm's internal TextureAtlas pages for a terminal (if WebGL renderer is active). */
function getAtlasPages(built: BuiltTerminal): HTMLCanvasElement[] {
  const renderer = (built.term as unknown as {
    _core?: {
      _renderService?: {
        _renderer?: {
          value?: {
            _charAtlas?: { pages?: Array<{ canvas: HTMLCanvasElement }> };
            _glyphRenderer?: { _atlas?: { pages?: Array<{ canvas: HTMLCanvasElement }> } };
          };
        };
      };
    };
  })._core?._renderService?._renderer?.value;
  const pages = renderer?._charAtlas?.pages ?? renderer?._glyphRenderer?._atlas?.pages ?? [];
  return pages.map((p) => p.canvas);
}

beforeEach(() => {
  priorClass = document.documentElement.className;
  applyThemeClass('dark');
  applyTheme({ mode: 'dark', appearance: { uiTheme: 'default', codeTheme: 'github' }, themes: [], filesStamp: 'test' });
  resetXtermThemeCache();
});

afterEach(() => {
  while (builtTerminals.length > 0) {
    builtTerminals.pop()!.dispose();
  }
  while (mounts.length > 0) {
    mounts.pop()!.remove();
  }
  document.documentElement.className = priorClass;
  resetXtermThemeCache();
});

describe('terminal WebGL2 release and restore (real Chromium)', () => {
  it.each(['cursor blinking', 'context lost'])('cancels WebGL timers on release (%s)', async (state) => {
    const mount = createMount();
    const built = buildTerminal(mount, { onInput: () => {} });
    builtTerminals.push(built);
    await frames();
    const { canvas, gl } = findWebglCanvas(mount)!;
    vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] });
    try {
      if (state === 'cursor blinking') {
        built.term.focus();
        vi.advanceTimersByTime(600);
        expect(document.activeElement === built.term.textarea).toBe(true);
      } else {
        const lost = new Promise<void>((resolve) => canvas.addEventListener('webglcontextlost', () => resolve(), { once: true }));
        gl.getExtension('WEBGL_lose_context')!.loseContext();
        await lost;
      }
      expect(vi.getTimerCount()).toBeGreaterThan(0);
      built.releaseWebgl();
      expect(vi.getTimerCount()).toBe(0);
      if (state === 'cursor blinking') expect(document.activeElement === built.term.textarea).toBe(true);
    } finally {
      vi.useRealTimers();
    }
  });

  it('releases WebGL2 on park and restores a painted canvas on warm reattach across repeated cycles', async () => {
    const handle = {};
    let mount = createMount();
    const built = buildTerminal(mount, { onInput: () => {} });
    builtTerminals.push(built);
    expect(built.hasWebgl).toBe(true);
    expect(built.canRestoreWebgl).toBe(true);

    await write(built, '\x1b[32mWAVE4B_READY\x1b[0m ▀▄█\r\n');
    await frames();

    for (let cycle = 0; cycle < 5; cycle += 1) {
      const before = findWebglCanvas(mount);
      expect(before).not.toBeNull();
      expect(before!.canvas.width).toBeGreaterThan(0);
      expect(before!.canvas.height).toBeGreaterThan(0);
      expect(before!.gl.isContextLost()).toBe(false);

      // Park: WebGL2 context is lost and canvas backing store is zeroed.
      built.releaseWebgl();
      built.detachMount();
      parkWarmTerminal({ terminalID: 'term-cycle', handle, paneId: 'pane-1', backend: 'home', built });
      expect(built.hasWebgl).toBe(false);
      expect(built.canRestoreWebgl).toBe(true);
      expect(before!.gl.isContextLost()).toBe(true);
      expect(before!.canvas.width).toBe(0);
      expect(before!.canvas.height).toBe(0);

      // Reopen into a fresh mount box and restore WebGL2.
      mount.remove();
      mount = createMount();
      const warm = takeWarmTerminal(handle, 'term-cycle');
      expect(warm).toBe(built);
      warm!.attachMount(mount);
      expect(warm!.restoreWebgl()).toBe(true);
      await write(warm!, `cycle-${cycle}\r\n`);
      await frames();

      const after = findWebglCanvas(mount);
      expect(after).not.toBeNull();
      expect(after!.canvas.width).toBeGreaterThan(0);
      expect(after!.canvas.height).toBeGreaterThan(0);
      expect(after!.gl.isContextLost()).toBe(false);
      expect(after!.gl.getError()).toBe(0);
      expect(warm!.term.buffer.active.getLine(0)?.translateToString(true)).toContain('WAVE4B_READY');
    }
  });

  it('releases WebGL2 on document hide and restores it when visible again', async () => {
    let hidden = false;
    const visibility = vi.spyOn(document, 'hidden', 'get').mockImplementation(() => hidden);
    try {
      const mount = createMount();
      const built = buildTerminal(mount, { onInput: () => {} });
      builtTerminals.push(built);
      await write(built, 'VISIBLE_BEFORE_HIDE\r\n');
      await frames();

      const first = findWebglCanvas(mount);
      expect(first).not.toBeNull();
      expect(first!.gl.isContextLost()).toBe(false);

      hidden = true;
      document.dispatchEvent(new Event('visibilitychange'));
      expect(built.hasWebgl).toBe(false);
      expect(built.canRestoreWebgl).toBe(true);
      expect(first!.gl.isContextLost()).toBe(true);

      hidden = false;
      document.dispatchEvent(new Event('visibilitychange'));
      await frames();

      const restored = findWebglCanvas(mount);
      expect(built.hasWebgl).toBe(true);
      expect(restored).not.toBeNull();
      expect(restored!.canvas.width).toBeGreaterThan(0);
      expect(restored!.gl.isContextLost()).toBe(false);
      expect(restored!.gl.getError()).toBe(0);
      expect(built.term.buffer.active.getLine(0)?.translateToString(true)).toContain('VISIBLE_BEFORE_HIDE');
    } finally {
      visibility.mockRestore();
    }
  });

  it('keeps a second live terminal healthy when the first collapses after populating a multi-page TextureAtlas', async () => {
    const errors: unknown[] = [];
    const onError = (event: ErrorEvent) => errors.push(event.error ?? event.message);
    window.addEventListener('error', onError);
    const consoleError = vi.spyOn(console, 'error').mockImplementation((...args) => {
      errors.push(args.join(' '));
    });
    try {
      const mountA = createMount();
      const termA = buildTerminal(mountA, { onInput: () => {} });
      builtTerminals.push(termA);
      // Populate enough rasterized glyphs on terminal A to grow xterm's shared
      // TextureAtlas onto >= 2 pages BEFORE terminal B joins.
      await populateMultiPageAtlas(termA, 0);
      const pagesBeforeB = getAtlasPages(termA);
      expect(pagesBeforeB.length).toBeGreaterThanOrEqual(2);
      for (const page of pagesBeforeB) {
        expect(page.width).toBeGreaterThan(0);
        expect(page.height).toBeGreaterThan(0);
      }

      const mountB = createMount();
      const termB = buildTerminal(mountB, { onInput: () => {} });
      builtTerminals.push(termB);
      expect(termB.hasWebgl).toBe(true);
      await write(termB, 'TERM_B_INITIAL\r\n');
      await frames(2);

      // Confirm terminal B actually shares terminal A's multi-page TextureAtlas.
      const pagesOnB = getAtlasPages(termB);
      expect(pagesOnB.length).toBeGreaterThanOrEqual(2);
      expect(pagesOnB[1]).toBe(pagesBeforeB[1]);

      // Collapse / release terminal A while terminal B stays live.
      const handleA = {};
      termA.releaseWebgl();
      termA.detachMount();
      parkWarmTerminal({ terminalID: 'term-a', handle: handleA, paneId: 'pane-a', backend: 'home', built: termA });
      expect(termA.hasWebgl).toBe(false);

      // Every shared atlas page (including page 1..n) must remain intact for B.
      for (const page of pagesOnB) {
        expect(page.width).toBeGreaterThan(0);
        expect(page.height).toBeGreaterThan(0);
      }

      // Write fresh multi-page glyphs into terminal B and force full redraws;
      // zeroing page 1..n of the shared atlas would throw InvalidStateError here.
      await populateMultiPageAtlas(termB, 10);
      await write(termB, '\x1b[1;38;5;196mTERM_B_AFTER_A_COLLAPSE\x1b[0m\r\n');
      termB.term.refresh(0, termB.term.rows - 1);
      await frames(3);

      const webglB = findWebglCanvas(mountB);
      expect(termB.hasWebgl).toBe(true);
      expect(webglB).not.toBeNull();
      expect(webglB!.canvas.width).toBeGreaterThan(0);
      expect(webglB!.canvas.height).toBeGreaterThan(0);
      expect(webglB!.gl.isContextLost()).toBe(false);
      expect(webglB!.gl.getError()).toBe(0);
      expect(errors).toEqual([]);

      // Cleanly dispose both terminals and verify B's WebGL2 context + all
      // shared atlas pages are finally released once no WebGL terminal remains.
      termA.dispose();
      termB.dispose();
      expect(webglB!.gl.isContextLost()).toBe(true);
      for (const page of pagesBeforeB) {
        expect(page.width).toBe(0);
        expect(page.height).toBe(0);
      }
    } finally {
      window.removeEventListener('error', onError);
      consoleError.mockRestore();
    }
  });
});
