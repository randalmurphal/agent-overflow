import { ignoreThrow } from '../../utils/ignoreFailure';
// Shared xterm.js construction for every terminal surface in the app — the
// app-owned thread terminal (TerminalBody) and the claude-tui take-control
// mirror (TakeControlTerminal). Both need the SAME load-bearing setup:
//
//   - The WebGL renderer (with DOM fallback) — required, not just for perf, so
//     box-drawing and block/quadrant glyphs (the ▀ ▄ █ ▌ ▐ TUI sprite art) tile
//     seamlessly instead of falling back to a seam-prone system font.
//   - Unicode 11 width tables, so emoji occupy the two cells the provider
//     TUIs lay them out at (xterm's default Unicode 6 tables give every emoji
//     one cell and shift the rest of the line left).
//   - The custom key handler: Shift+Enter → newline (not submit), the
//     clipboard chords (terminalKeys.ts), the font-zoom chords bubbling to the
//     app, and the app-chord escape predicate that lets pane-nav / refresh /
//     tab chords bubble to the window handler.
//   - Right-click: copy the selection if there is one, otherwise paste (the
//     VS Code `copyPaste` behavior), instead of the webview's context menu.
//   - The one notification of every change to the buffer, which the
//     surface's find (terminalFind.svelte.ts) re-searches on.
//
// Keeping this in one place means the two surfaces can't drift on glyph
// rendering or key handling. The only thing the caller owns is where input
// goes: `onInput` receives every keystroke the widget produces internally
// (currently the Shift+Enter newline), and the caller separately wires
// `term.onData(onInput)` for the main keystroke stream — so a single gate (e.g.
// the take-control read-only lease) governs both paths. Paste goes through
// `term.paste`, which emits onData, so the same gate covers it.
// `acceptsPaste` refuses a paste whose clipboard read finished after
// keyboard focus left for the surface's find bar.

import { Terminal, type IDisposable } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';
import { Unicode11Addon } from '@xterm/addon-unicode11';
import { WebLinksAddon } from '@xterm/addon-web-links';
import { WebglAddon } from '@xterm/addon-webgl';
import '@xterm/xterm/css/xterm.css';
import { getResolvedTheme } from '../../stores/themeMode.svelte';
import { getSettings } from '../../stores/settings.svelte';
import { getXtermTheme } from './terminalTheme';
import { eventEscapesTerminalToCommand } from '../../stores/keybindings.svelte';
import { TERMINAL_ESCAPE_COMMAND_IDS } from '../../stores/paneNavCommands';
import { copyToClipboard } from '../../utils/clipboard';
import { handleExternalURL } from '../../stores/externalLinks';
import { addErrorToast, addToast } from '../../stores/toast.svelte';
import { errString } from '../../utils/errors';
import { clipboardChordFor, isFontZoomChord } from './terminalKeys';
import { isMacPlatform } from '../../utils/platform';
import { isCompactLayout } from '../../stores/layoutMode.svelte';
import { createTerminalFindLayer, type TerminalFindLayer } from './terminalFindLayer';
import { isLocalEnter } from '../../utils/localEnter';
import { createLifetime, type Lifetime } from '../../utils/lifetime';
import { createStore } from '../../utils/store.svelte';

const store = createStore();
// Every currently attached WebglAddon across live terminals. xterm shares one
// TextureAtlas across terminals with equal config, and a joining terminal only
// receives page 0 (`textureAtlas` / `onChangeTextureAtlas`), never existing
// pages 1..n. Zeroing atlas canvases is therefore safe ONLY when no other
// terminal has WebGL attached (`activeWebglAddons.size === 0` after release,
// or `<= 1` during a single-terminal atlas swap or page removal).
const activeWebglAddons = store.collection(new Set<WebglAddon>());
// WeakRefs to TextureAtlas page canvases seen by any attached WebglAddon.
// WeakRefs avoid retaining abandoned atlases across theme/font/DPR swaps while
// letting the last releasing terminal zero every page (including pages 1..n
// created before the last terminal joined).
const liveAtlasCanvasRefs = store.collection(new Set<WeakRef<HTMLCanvasElement>>());

function trackAtlasCanvas(
  owned: Set<HTMLCanvasElement>,
  canvas: HTMLCanvasElement | null | undefined,
): void {
  if (!canvas) return;
  owned.add(canvas);
  for (const ref of liveAtlasCanvasRefs) {
    const existing = ref.deref();
    if (!existing) {
      liveAtlasCanvasRefs.delete(ref);
    } else if (existing === canvas) {
      return;
    }
  }
  liveAtlasCanvasRefs.add(new WeakRef(canvas));
}

function removeAtlasCanvasRef(canvas: HTMLCanvasElement): void {
  for (const ref of liveAtlasCanvasRefs) {
    const existing = ref.deref();
    if (!existing || existing === canvas) {
      liveAtlasCanvasRefs.delete(ref);
    }
  }
}

function releaseAllTrackedAtlasCanvases(): void {
  for (const ref of liveAtlasCanvasRefs) {
    const canvas = ref.deref();
    if (canvas) {
      ignoreThrow(() => releaseCanvasBackingStore(canvas), 'best-effort');
    }
  }
  liveAtlasCanvasRefs.clear();
}

function releaseCanvasBackingStore(canvas: HTMLCanvasElement): void {
  canvas.width = 0;
  canvas.height = 0;
}

const isMac = isMacPlatform();

/** Viewport cells under the find bar: the top `rows` rows, columns `from`
 * through `to`. */
export interface TerminalObscured {
  rows: number;
  from: number;
  to: number;
}

const NOTHING_OBSCURED: TerminalObscured = { rows: 0, from: 0, to: -1 };

export interface BuildTerminalOptions {
  // Receives input the widget produces internally (the Shift+Enter newline).
  // Wire the same function into `term.onData` for the main keystroke stream so
  // one gate governs both paths.
  onInput: (data: string) => void;
  // Reports whether the owning surface has been torn down. Paste is the one
  // handler that writes back to the terminal AFTER an async gap (the clipboard
  // read), so if the component unmounts mid-read this guard drops the late
  // write rather than touching a disposed xterm. Lifecycle stays owned by the
  // caller; buildTerminal just consults it. Optional — omit for surfaces with
  // no teardown race.
  isDisposed?: () => boolean;
  // False while a paste must not reach the terminal. Checked when the
  // clipboard answers.
  acceptsPaste?: () => boolean;
}

export interface BuiltTerminal {
  term: Terminal;
  fit: FitAddon;
  /** True when the WebGL2 renderer currently holds a live canvas. */
  readonly hasWebgl: boolean;
  /** True when WebGL2 is attached or intentionally suspended (parked/hidden)
   * and can be restored on reattach; false after genuine GPU context loss or
   * when WebGL2 is unavailable. */
  readonly canRestoreWebgl: boolean;
  /** Tear down the WebGL2 renderer, release GPU context + unshared atlas
   * canvases, and fall back to the lightweight DOM renderer while parked or
   * hidden. */
  releaseWebgl(): void;
  /** Re-attach the WebGL2 renderer after `releaseWebgl()`. */
  restoreWebgl(): boolean;
  /**
   * Fires after every change to the buffer: parsed output (which covers a
   * full reset, the alternate screen and scrollback trimming), a resize,
   * `clear()` and `reset()`.
   */
  onBufferChange(listener: () => void): IDisposable;
  /** The cells the surface's find bar overlay covers. */
  obscured(): TerminalObscured;
  /** Fires when the find bar overlay's size changes, opening included. */
  onObscuredChange(listener: () => void): IDisposable;
  /** Find's paint over the grid (terminalFindLayer.ts). */
  findLayer: TerminalFindLayer;
  paste: () => void;
  /** The clipboard text, for a paste that goes elsewhere (the find bar). */
  readClipboard: () => Promise<string>;
  /** Update lifecycle/input callbacks when reusing a warm terminal instance. */
  rebind(options: BuildTerminalOptions): void;
  /** Attach the xterm host element and contextmenu handler to a mount box. */
  attachMount(mount: HTMLDivElement): void;
  /** Detach the xterm host element and contextmenu handler without disposing WebGL. */
  detachMount(): void;
  /** Release WebGL2 resources, DOM listeners, find layer and the xterm instance. */
  dispose(): void;
}

// Build the xterm instance with its addons attached to the mount node. Extracted
// so the long renderer-choice rationale doesn't bury the replay/drain ordering
// in each terminal surface, and so both surfaces share identical glyph + key
// handling.
// `paste` is the clipboard-to-PTY route the widget's own chord and right-click
// use, exposed so the compact key row (which has neither) offers the same
// action with the same failure toast. The Unicode 11 width tables
// (`terminal.unicode`) need `allowProposedApi`.
export function buildTerminal(
  initialMount: HTMLDivElement,
  initialOptions: BuildTerminalOptions,
): BuiltTerminal {
  let currentOptions: BuildTerminalOptions = { ...initialOptions };
  let currentMount: HTMLDivElement | null = null;
  // Owns the listeners on `currentMount` until it is detached.
  let mountLife: Lifetime | null = null;
  let webglAddon: WebglAddon | null = null;
  let webglCanvas: HTMLCanvasElement | null = null;
  let webglContext: WebGL2RenderingContext | WebGLRenderingContext | null = null;
  let webglAtlasDisposables: IDisposable[] = [];
  const ownedAtlasCanvases = new Set<HTMLCanvasElement>();
  let hasWebgl = false;
  let webglSuspended = false;
  let webglLost = false;
  let disposed = false;

  const host = initialMount.ownerDocument.createElement('div');
  host.style.cssText = 'position:relative;flex:1 1 0%;min-height:0;width:100%;height:100%';

  const terminal = new Terminal({
    convertEol: false,
    cursorBlink: true,
    fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", "Courier New", monospace',
    // The app font-size setting (the mod+/- zoom chords). The surface keeps
    // `options.fontSize` in step with the setting afterwards and refits.
    fontSize: getSettings().fontSize,
    // 1.0 so Unicode half-block / box-drawing glyphs (▀ ▄ █) tile with no
    // vertical gap — TUI sprite art and box borders render contiguously. A
    // larger line-height makes each cell taller than the glyph and breaks block
    // art into banded strips.
    lineHeight: 1.0,
    scrollback: 4000,
    allowProposedApi: true,
    theme: getXtermTheme(getResolvedTheme()),
  });

  const fitAddon = new FitAddon();
  terminal.loadAddon(fitAddon);
  // Emoji width. xterm's built-in tables are Unicode 6, under which every
  // emoji (😀 🚀 ✅ ⚡ …) is ONE cell; Claude Code's Ink layout (string-width)
  // and Codex's ratatui both lay them out as TWO, so each emoji on a line
  // shifted everything after it one column left and broke box borders. The
  // Unicode 11 tables agree with the TUIs on the emoji class (VS Code ships
  // the same addon as its default). Measured in /tmp/xterm-uni, 2026-09-02.
  terminal.loadAddon(new Unicode11Addon());
  terminal.unicode.activeVersion = '11';
  // A dev server started in this terminal prints its URL here, so xterm's
  // link provider IS the open-in-browser affordance for this surface — no
  // extra chrome needed. What it must not do is use its default handler:
  // that calls window.open, which bypasses internal/externalurl and so
  // loses the WSL → Windows browser bridge (a loopback link would open in
  // a Linux/WSLg browser, or nowhere). Route through the same wrapper the
  // document-level link delegate uses, which validates http(s) and picks
  // the host binding or window.open by run mode.
  terminal.loadAddon(new WebLinksAddon((_event, uri) => void handleExternalURL(uri)));

  // `clear()` and `reset()` change the buffer without a write, so they
  // announce themselves here, whoever calls them.
  const bufferListeners = new Set<() => void>();
  function bufferChanged(): void {
    for (const listener of bufferListeners) listener();
  }
  terminal.onWriteParsed(bufferChanged);
  terminal.onResize(bufferChanged);
  const clear = terminal.clear.bind(terminal);
  terminal.clear = () => {
    clear();
    bufferChanged();
  };
  const reset = terminal.reset.bind(terminal);
  terminal.reset = () => {
    reset();
    bufferChanged();
  };
  function listen(listeners: Set<() => void>, listener: () => void): IDisposable {
    listeners.add(listener);
    return { dispose: () => listeners.delete(listener) };
  }

  // The surface floats its find bar over the top of the grid
  // (data-terminal-find-overlay inside data-terminal-find-host).
  function findOverlay(): Element | null {
    return host.closest('[data-terminal-find-host]')?.querySelector('[data-terminal-find-overlay]') ?? null;
  }
  function obscured(): TerminalObscured {
    const overlay = findOverlay();
    const screen = terminal.element?.querySelector('.xterm-screen');
    if (!overlay || !screen || terminal.rows === 0 || terminal.cols === 0) return NOTHING_OBSCURED;
    const bar = overlay.getBoundingClientRect();
    const grid = screen.getBoundingClientRect();
    if (bar.height === 0 || bar.width === 0) return NOTHING_OBSCURED;
    const cellWidth = grid.width / terminal.cols;
    const rows = Math.min(terminal.rows, Math.max(0, Math.ceil((bar.bottom - grid.top) / (grid.height / terminal.rows))));
    const from = Math.max(0, Math.floor((bar.left - grid.left) / cellWidth));
    const to = Math.min(terminal.cols - 1, Math.ceil((bar.right - grid.left) / cellWidth) - 1);
    return to < from ? NOTHING_OBSCURED : { rows, from, to };
  }
  function onObscuredChange(listener: () => void): IDisposable {
    const overlay = findOverlay();
    if (!overlay) return { dispose: () => {} };
    const life = createLifetime();
    life.observe(new ResizeObserver(() => listener()), overlay);
    return { dispose: life.dispose };
  }

  // Copy the selection and drop the highlight, so the next Ctrl+C / right-
  // click is a SIGINT / paste again rather than a second copy. The highlight
  // stays on a failed write so the user can retry after the toast.
  function copySelection(): void {
    void copyToClipboard(terminal.getSelection()).then((ok) => {
      if (!ok) {
        addToast('error', 'Copy failed: clipboard unavailable');
        return;
      }
      if (!disposed && !currentOptions.isDisposed?.()) terminal.clearSelection();
    });
  }

  // Read the clipboard and feed it through term.paste so xterm honors
  // bracketed-paste mode (multi-line safety) and the caller's onData gate sees
  // it. readText can reject (permission/focus) — surface it, never swallow.
  //
  // A plain-HTTP remote page has no `navigator.clipboard` at all (the API is
  // secure-context only), and reading `.readText` off undefined would throw
  // synchronously out of the event handler; fold it into the same rejection
  // so it reaches the same toast.
  function readClipboardText(): Promise<string> {
    if (!navigator.clipboard) {
      return Promise.reject(new Error('clipboard unavailable on this connection'));
    }
    return navigator.clipboard.readText();
  }

  function pasteClipboard(): void {
    const capturedOptions = currentOptions;
    readClipboardText()
      .then((text) => {
        // The surface may have unmounted while the clipboard read was in
        // flight; never write into a disposed or detached xterm.
        if (
          text &&
          !disposed &&
          capturedOptions === currentOptions &&
          !capturedOptions.isDisposed?.() &&
          (capturedOptions.acceptsPaste?.() ?? true)
        ) {
          terminal.paste(text);
        }
      })
      .catch((err) => {
        console.error('terminal: clipboard paste failed', err);
        addErrorToast(`Paste failed: ${errString(err)}`, err);
      });
  }

  // Right-click is copy-or-paste (VS Code's `copyPaste`): with a selection it
  // copies and clears it; without one it pastes. The webview's own context
  // menu is suppressed either way. xterm's own contextmenu listener (on its
  // inner element, so it runs first) only repositions the hidden textarea.
  //
  // Not under compact: there a `contextmenu` is the long-press bridge's
  // synthetic event (utils/longPressContextMenu.ts), and a held finger must
  // not paste the clipboard into the shell. Nothing is prevented either, so
  // an unhandled synthetic event is forgotten and the engine keeps its own
  // touch selection. The key row carries Paste on that layout.
  function handleContextMenu(event: MouseEvent): void {
    if (isCompactLayout()) return;
    event.preventDefault();
    if (terminal.hasSelection()) copySelection();
    else pasteClipboard();
  }

  function detachMount(): void {
    // Svelte 5 detaches the DOM before running `onDestroy`, so removing a
    // focused terminal never dispatches a native `blur` on xterm's helper
    // textarea. Explicitly blur while still alive so CursorBlinkStateManager
    // stops its 600ms timer while parked and unfocused warm reattaches never
    // render a phantom active cursor.
    if (!disposed && terminal.textarea) {
      terminal.blur();
      if (terminal.element?.classList.contains('focus')) {
        terminal.textarea.dispatchEvent(new FocusEvent('blur'));
      }
    }
    mountLife?.dispose();
    mountLife = null;
    currentMount = null;
    if (host.parentNode) host.remove();
  }

  function attachMount(mount: HTMLDivElement): void {
    if (currentMount === mount && host.parentNode === mount) return;
    detachMount();
    currentMount = mount;
    mount.appendChild(host);
    mountLife = createLifetime();
    mountLife.listen(mount, 'contextmenu', handleContextMenu);
    const doc = mount.ownerDocument;
    mountLife.listen(doc, 'visibilitychange', () => {
      if (disposed || currentMount !== mount) return;
      if (doc.hidden) {
        releaseWebgl();
      } else if (webglSuspended) {
        restoreWebgl();
      }
    });
  }

  attachMount(initialMount);
  terminal.open(host);

  // A wheel something already claimed (Ctrl+wheel stepping Interface
  // scale, stores/zoom.ts) is not the terminal's: no scrollback scroll and
  // no wheel report to a program that tracks the mouse.
  terminal.attachCustomWheelEventHandler((event) => !event.defaultPrevented);

  // Runs on every keydown in a focused xterm. It first fully consumes the
  // in-widget special cases handled below — Shift+Enter (newline) and the
  // clipboard chords — so they never reach the shell. The font-zoom chords are
  // released to the window (xterm skips them, no preventDefault) so the app's
  // zoom listener resizes everything, this terminal included. Everything else
  // falls to the escape predicate: app chords that stay active inside a
  // focused terminal bubble to App.svelte's window keydown handler instead of
  // being encoded to the PTY — pane navigation (alt+h/l, alt+shift+h/l),
  // terminal.refresh (alt+shift+r), and terminal tab/pane management.
  // Returning false makes xterm skip its own handling WITHOUT preventDefault/
  // stopPropagation, so the event reaches the app. Chords still gated on
  // !terminalFocus are not matched by the predicate and fall through to the
  // shell as before. The predicate reads live bindings, so a user rebind takes
  // effect immediately.
  terminal.attachCustomKeyEventHandler((event) => {
    if (event.type !== 'keydown') return true;
    // Shift+Enter inserts a newline instead of submitting. xterm's default
    // sends CR (which the shell submits); we send LF (\n) — the byte Claude
    // Code / Codex (and anything binding Ctrl+J) read as "new line, don't
    // submit". At a bare shell LF is accept-line, identical to the CR it
    // replaces, so the prompt is unaffected. We route the byte through onInput
    // (so the caller's input gate governs it) and fully consume the event:
    // returning false stops xterm's CR, preventDefault stops the browser
    // inserting a stray newline into xterm's helper textarea, and
    // stopPropagation keeps it from reaching App.svelte's window keydown
    // handler. Only the bare chord qualifies — Ctrl/Alt/Meta+Enter fall through
    // so mod+enter (sidebar.cursor.open) isn't stolen.
    if (
      isLocalEnter(event) &&
      event.shiftKey
    ) {
      event.preventDefault();
      event.stopPropagation();
      currentOptions.onInput('\n');
      return false;
    }
    const chord = clipboardChordFor(event, isMac);
    if (chord) {
      // Plain Ctrl+C is a copy only over a selection; otherwise it is the
      // shell's SIGINT and must reach the PTY untouched.
      if (chord === 'copyIfSelected' && !terminal.hasSelection()) return true;
      event.preventDefault();
      event.stopPropagation();
      if (chord === 'paste') pasteClipboard();
      // A copy chord with no selection is a no-op but still consumed (never
      // meant for the shell).
      else if (terminal.hasSelection()) copySelection();
      return false;
    }
    if (isFontZoomChord(event)) return false;
    return !eventEscapesTerminalToCommand(event, TERMINAL_ESCAPE_COMMAND_IDS);
  });

  // Renderer choice is load-bearing for TUI art, not just perf. xterm draws
  // box-drawing AND block/quadrant glyphs (U+2500–259F — the ▀ ▄ █ ▌ ▐ and
  // quadrant ▖▗▘▙▚▛▜▝▞▟ that Claude Code's startup sprite is built from) with
  // its own pixel-perfect custom-glyph atlas, but ONLY on the canvas/WebGL
  // renderers. The default DOM renderer emits text and defers those glyphs to
  // the system font, which tiles them with seams/misalignment (the fragmented-
  // sprite bug). WebGL needs a WebGL2 context; construction throws if it's
  // unavailable (headless tests, or any webview that disables 3D APIs), and
  // onContextLoss reverts to the DOM renderer if the GPU drops the context at
  // runtime.
  function findWebglCanvas(): {
    canvas: HTMLCanvasElement | null;
    gl: WebGL2RenderingContext | WebGLRenderingContext | null;
  } {
    const canvases = terminal.element?.querySelectorAll('canvas') ?? [];
    for (const canvas of canvases) {
      if (canvas.classList.contains('xterm-link-layer')) continue;
      let gl: WebGL2RenderingContext | WebGLRenderingContext | null = null;
      ignoreThrow(() => {
        gl = canvas.getContext('webgl2') ?? canvas.getContext('webgl');
      }, 'best-effort');
      if (gl) return { canvas, gl };
    }
    return { canvas: null, gl: null };
  }

  function releaseWebgl(): void {
    if (!webglAddon) return;
    const wasActive = hasWebgl;
    const canvases = Array.from(terminal.element?.querySelectorAll('canvas') ?? []);
    const capturedCanvas = webglCanvas;
    let capturedGl = webglContext;
    if (!capturedGl) {
      capturedGl = findWebglCanvas().gl;
    }
    for (const d of webglAtlasDisposables) {
      ignoreThrow(() => d.dispose(), 'best-effort');
    }
    webglAtlasDisposables = [];

    const addon = webglAddon;
    webglAddon = null;
    webglCanvas = null;
    webglContext = null;
    hasWebgl = false;
    activeWebglAddons.delete(addon);
    ownedAtlasCanvases.clear();
    if (!disposed && !webglLost && wasActive) {
      webglSuspended = true;
    }

    // Zero DOM/WebGL canvas dimensions FIRST while the GL context is still
    // valid: on WebKit/macOS, setting width=0/height=0 after loseContext()
    // skips GraphicsContextGL::reshape(0, 0) and retains the triple-buffered
    // IOSurface swap chain.
    if (capturedCanvas && !canvases.includes(capturedCanvas)) {
      canvases.push(capturedCanvas);
    }
    for (const canvas of canvases) {
      ignoreThrow(() => releaseCanvasBackingStore(canvas), 'best-effort');
    }

    // Dispose the addon BEFORE losing the GL context so xterm deletes GL
    // buffers/textures/programs cleanly, unregisters its webglcontextlost
    // listener (preventing a 3s restoration timer retaining the renderer),
    // and removes this terminal from the shared TextureAtlas cache.
    ignoreThrow(() => addon.dispose(), 'best-effort');

    // Explicitly lose the WebGL context so WebKit/Chromium release GPU/Metal
    // resources immediately rather than waiting for GC finalization.
    ignoreThrow(() => {
      capturedGl?.getExtension('WEBGL_lose_context')?.loseContext();
    }, 'best-effort');

    // Zero tracked TextureAtlas 2D canvases only when NO other live terminal
    // still has WebGL attached (a joining terminal shares existing pages 1..n
    // without receiving onAddTextureAtlasCanvas for them).
    if (activeWebglAddons.size === 0) {
      releaseAllTrackedAtlasCanvases();
    }
  }

  function attachWebgl(): boolean {
    if (disposed || webglLost || webglAddon) return hasWebgl;
    let webgl: WebglAddon | null = null;
    let active = true;
    try {
      webgl = new WebglAddon();
      const currentWebgl = webgl;
      webgl.onContextLoss(() => {
        if (disposed || webglAddon !== currentWebgl) return;
        console.warn('terminal: WebGL context lost; reverting to DOM renderer');
        webglLost = true;
        webglSuspended = false;
        releaseWebgl();
      });
      if (typeof webgl.onChangeTextureAtlas === 'function') {
        webglAtlasDisposables.push(
          webgl.onChangeTextureAtlas((nextCanvas) => {
            if (!active || (webglAddon && webglAddon !== currentWebgl)) return;
            const soleWebgl = activeWebglAddons.size <= 1;
            for (const prev of ownedAtlasCanvases) {
              if (prev === nextCanvas) continue;
              if (soleWebgl) {
                ignoreThrow(() => releaseCanvasBackingStore(prev), 'best-effort');
                removeAtlasCanvasRef(prev);
              }
            }
            ownedAtlasCanvases.clear();
            trackAtlasCanvas(ownedAtlasCanvases, nextCanvas);
          }),
        );
      }
      if (typeof webgl.onAddTextureAtlasCanvas === 'function') {
        webglAtlasDisposables.push(
          webgl.onAddTextureAtlasCanvas((canvas) => {
            if (!active || (webglAddon && webglAddon !== currentWebgl)) return;
            trackAtlasCanvas(ownedAtlasCanvases, canvas);
          }),
        );
      }
      if (typeof webgl.onRemoveTextureAtlasCanvas === 'function') {
        webglAtlasDisposables.push(
          webgl.onRemoveTextureAtlasCanvas((canvas) => {
            if (!active || (webglAddon && webglAddon !== currentWebgl)) return;
            ownedAtlasCanvases.delete(canvas);
            if (activeWebglAddons.size <= 1) {
              ignoreThrow(() => releaseCanvasBackingStore(canvas), 'best-effort');
              removeAtlasCanvasRef(canvas);
            }
          }),
        );
      }
      activeWebglAddons.add(webgl);
      terminal.loadAddon(webgl);
      webglAddon = webgl;
      trackAtlasCanvas(ownedAtlasCanvases, webgl.textureAtlas);
      const found = findWebglCanvas();
      webglCanvas = found.canvas ?? terminal.element?.querySelector('canvas') ?? null;
      webglContext = found.gl;
      hasWebgl = Boolean(webglCanvas);
      webglSuspended = false;
      return hasWebgl;
    } catch (err) {
      active = false;
      if (webgl) activeWebglAddons.delete(webgl);
      for (const d of webglAtlasDisposables) {
        ignoreThrow(() => d.dispose(), 'best-effort');
      }
      webglAtlasDisposables = [];
      ownedAtlasCanvases.clear();
      webglLost = true;
      webglSuspended = false;
      console.warn(
        'terminal: WebGL renderer unavailable; using DOM renderer ' +
          '(block/box glyphs fall back to the system font)',
        err,
      );
      return false;
    }
  }

  function restoreWebgl(): boolean {
    if (disposed || webglLost) return false;
    if (webglAddon) return hasWebgl;
    if (currentMount?.ownerDocument.hidden) return false;
    const attached = attachWebgl();
    if (attached && terminal.rows > 0) {
      ignoreThrow(() => terminal.refresh(0, terminal.rows - 1), 'best-effort');
    }
    return attached;
  }

  if (initialMount.ownerDocument.hidden) {
    webglSuspended = true;
  } else {
    attachWebgl();
  }

  const findLayer = createTerminalFindLayer(host, terminal);

  function dispose(): void {
    if (disposed) return;
    disposed = true;
    webglSuspended = false;
    // Release WebGL2 BEFORE detaching the host so canvas zeroing runs while
    // the GL context is valid (and while attached for direct callers).
    releaseWebgl();
    detachMount();
    findLayer.clear();
    bufferListeners.clear();
    terminal.dispose();
  }

  return {
    term: terminal,
    fit: fitAddon,
    get hasWebgl() { return hasWebgl; },
    get canRestoreWebgl() { return !disposed && !webglLost && (hasWebgl || webglSuspended); },
    releaseWebgl,
    restoreWebgl,
    onBufferChange: (listener) => listen(bufferListeners, listener),
    obscured,
    onObscuredChange,
    findLayer,
    paste: pasteClipboard,
    readClipboard: readClipboardText,
    rebind(nextOptions) {
      currentOptions = { ...nextOptions };
    },
    attachMount,
    detachMount,
    dispose,
  };
}
