import { cleanup, fireEvent, render, screen } from '@testing-library/svelte';
import { tick } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi, type MockInstance } from 'vitest';

import TerminalBody from './TerminalBody.svelte';
import { createThreadTerminalState, PENDING_OUTPUT_LIMITS } from '../../stores/terminalStore.svelte';
import { resyncTerminalOutputs } from '../../stores/eventsTerminal';
import { HOME_BACKEND } from '../../transport/backendKey';
import type { TerminalSessionSummary } from '../../types/terminal';
import { encodeTerminalInput } from '../../types/terminal';
import { eventEscapesTerminalToCommand } from '../../stores/keybindings.svelte';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import { copyToClipboard } from '../../utils/clipboard';
import { addErrorToast, addToast } from '../../stores/toast.svelte';
import { applySettingsSnapshot } from '../../stores/settings.svelte';
import { terminalFindKey } from './terminalFind.svelte';
import { setResolvedThemeForTest } from '../../../test/mocks/resolvedThemeMock.svelte';
import PaneFindBar from '../panes/PaneFindBar.svelte';
import {
  getPaneFind,
  getPaneFindProvider,
  isPaneFindOpen,
  openPaneFind,
  registerPaneFindProvider,
  setPaneFindQuery,
} from '../../stores/paneFind.svelte';

// xterm can't render under happy-dom (no real canvas/WebGL context), and these
// tests need to observe the exact ORDER of write() calls — so swap in a fake
// Terminal that records every write as a decoded string. The addons are stubbed
// to no-ops; only the write sequence matters here.
const mocks = vi.hoisted(() => {
  const writes: string[] = [];
  // [cols, rows] of each term.resize() call, plus a unified ordered timeline of
  // resize/write calls, so a test can assert the grid is sized to the backend
  // dimensions BEFORE the replay frame is written (Fix A — reopen corruption).
  const resizes: Array<[number, number]> = [];
  const timeline: string[] = [];
  // Decoded payloads added here make write() throw, simulating an xterm write
  // failure mid-drain (drives the gate-stays-open regression test).
  const throwOn = new Set<string>();
  const decoder = new TextDecoder();
  let lastTerminal: FakeTerminal | null = null;
  let produceWebglCanvas = false;
  const webglAddons: FakeWebglAddon[] = [];
  const track = (terminal: FakeTerminal): void => {
    lastTerminal = terminal;
  };
  class FakeWebglAddon {
    canvas: HTMLCanvasElement | null = null;
    disposed = false;
    loseContext = vi.fn();
    constructor() {
      webglAddons.push(this);
    }
    activate(terminal: FakeTerminal): void {
      if (!produceWebglCanvas || !terminal.element) return;
      const canvas = terminal.element.ownerDocument.createElement('canvas');
      canvas.width = 640;
      canvas.height = 240;
      const loseContext = this.loseContext;
      (canvas as unknown as { getContext: (id: string) => unknown }).getContext = (id: string) =>
        id === 'webgl2'
          ? { getExtension: (name: string) => (name === 'WEBGL_lose_context' ? { loseContext } : null) }
          : null;
      terminal.element.appendChild(canvas);
      this.canvas = canvas;
    }
    onContextLoss(): void {}
    dispose(): void {
      this.disposed = true;
      this.canvas?.remove();
    }
  }
  class FakeTerminal {
    options: Record<string, unknown>;
    dataHandler: ((data: string) => void) | null = null;
    // Captured so a test can invoke the registered handler directly.
    keyEventHandler: ((event: KeyboardEvent) => boolean) | null = null;
    wheelEventHandler: ((event: WheelEvent) => boolean) | null = null;
    // Clipboard surface: a test sets `selection`, and `pastes` records every
    // term.paste(...) the handler issues. `clears` counts term.clear() calls
    // (the terminal.clear command reaching this xterm through the handle).
    selection = '';
    pastes: string[] = [];
    // Stand-in for xterm's hidden helper textarea, so focus tests have a real
    // focusable node inside the mount to observe.
    textarea: HTMLTextAreaElement | null = null;
    element: HTMLDivElement | null = null;
    clears = 0;
    unicode = { activeVersion: '6' };
    constructor(options: Record<string, unknown> = {}) {
      this.options = { ...options };
      track(this);
    }
    loadAddon(addon: unknown): void {
      if (addon instanceof FakeWebglAddon) addon.activate(this);
    }
    open(mount?: HTMLElement): void {
      if (!mount) return;
      if (produceWebglCanvas) {
        const wrapper = mount.ownerDocument.createElement('div');
        wrapper.className = 'xterm';
        mount.appendChild(wrapper);
        this.element = wrapper;
      }
      const el = mount.ownerDocument.createElement('textarea');
      el.setAttribute('data-testid', 'fake-xterm-textarea');
      mount.appendChild(el);
      this.textarea = el;
    }
    // Real xterm routes term.input through the same pipeline a keystroke takes,
    // so onData fires. The key row depends on exactly that.
    input(data: string): void {
      this.dataHandler?.(data);
    }
    hasSelection(): boolean {
      return this.selection.length > 0;
    }
    getSelection(): string {
      return this.selection;
    }
    clearSelection(): void {
      this.selection = '';
    }
    blur(): void {}
    refresh(): void {}
    paste(data: string): void {
      this.pastes.push(data);
    }
    clear(): void {
      this.clears += 1;
    }
    attachCustomKeyEventHandler(handler: (event: KeyboardEvent) => boolean): void {
      this.keyEventHandler = handler;
    }
    attachCustomWheelEventHandler(handler: (event: WheelEvent) => boolean): void {
      this.wheelEventHandler = handler;
    }
    // Real xterm parses writes on a later task and calls `parsed` after
    // every earlier write; the fake keeps that order. An empty write only
    // waits for the writes before it, so it records nothing but its parse.
    write(data: Uint8Array | string, parsed?: () => void): void {
      const text = typeof data === 'string' ? data : decoder.decode(data);
      if (throwOn.has(text)) throw new Error(`xterm write failed: ${text}`);
      if (text !== '') {
        writes.push(text);
        timeline.push(`write:${text}`);
      }
      if (parsed) {
        setTimeout(() => {
          // An earlier test's terminal parses into nobody's timeline.
          if (lastTerminal === this) timeline.push('parsed');
          parsed();
        });
      }
    }
    resets = 0;
    reset(): void {
      this.resets += 1;
      timeline.push('reset');
    }
    // The buffer find scans (terminalFind.svelte.ts): one row of text.
    // Its paint logs on timeline (`onRender`).
    bufferText = 'needle';
    get buffer() {
      const text = this.bufferText;
      const cell = { chars: '', getWidth: (): number => 1, getChars(): string { return this.chars; } };
      const line = {
        isWrapped: false,
        length: 80,
        getCell(x: number) {
          cell.chars = text[x] ?? '';
          return cell;
        },
        translateToString(trim?: boolean, start = 0, end = 80): string {
          const slice = text.padEnd(80).slice(start, end);
          return trim ? slice.trimEnd() : slice;
        },
      };
      return { active: { type: 'normal', length: 1, baseY: 0, cursorY: 0, viewportY: 0, getNullCell: () => cell, getLine: (row: number) => (row === 0 ? line : undefined) }, onBufferChange: () => ({ dispose(): void {} }) };
    }
    registerMarker() {
      return {
        line: 0,
        isDisposed: false,
        dispose(): void {
          this.isDisposed = true;
        },
      };
    }
    // Find's layer (terminalFindLayer.ts) listens to renders while it has
    // matches to paint.
    onRender(): { dispose(): void } {
      timeline.push('paint');
      let live = true;
      return {
        dispose(): void {
          if (!live) return;
          live = false;
          timeline.push('unpaint');
        },
      };
    }
    scrollLines(): void {}
    resize(columns: number, rows: number): void {
      resizes.push([columns, rows]);
      timeline.push(`resize:${columns}x${rows}`);
    }
    onData(handler: (data: string) => void): { dispose(): void } {
      this.dataHandler = handler;
      return { dispose(): void {} };
    }
    onWriteParsed(): { dispose(): void } {
      return { dispose(): void {} };
    }
    onResize(): { dispose(): void } {
      return { dispose(): void {} };
    }
    focus(): void {
      this.textarea?.focus();
    }
    disposed = false;
    dispose(): void {
      this.disposed = true;
      timeline.push('dispose');
    }
    get rows(): number {
      return 24;
    }
    get cols(): number {
      return 80;
    }
  }
  return {
    writes,
    resizes,
    timeline,
    throwOn,
    FakeTerminal,
    FakeWebglAddon,
    webglAddons,
    setProduceWebglCanvas: (enabled: boolean): void => {
      produceWebglCanvas = enabled;
    },
    getLastTerminal: (): FakeTerminal | null => lastTerminal,
    GetTerminalReplay: vi.fn(),
    WriteTerminal: vi.fn(async () => {}),
    ResizeTerminal: vi.fn(async () => {}),
  };
});

// The key handler delegates the escape decision to this predicate; its own
// logic (which chords escape) is unit-tested in keybindings.svelte.test.ts.
// Here we mock it to verify the handler's wiring in isolation.
vi.mock('../../stores/keybindings.svelte', () => ({
  eventEscapesTerminalToCommand: vi.fn(() => false),
}));

vi.mock('@xterm/xterm', () => ({ Terminal: mocks.FakeTerminal }));
vi.mock('@xterm/addon-fit', () => ({ FitAddon: class { fit(): void {} } }));
// A theme a test can flip, to drive the body's palette effect.
vi.mock('../../stores/themeMode.svelte', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../stores/themeMode.svelte')>()),
  getResolvedTheme: (await import('../../../test/mocks/resolvedThemeMock.svelte')).getResolvedThemeMock,
}));
vi.mock('@xterm/addon-unicode11', () => ({ Unicode11Addon: class {} }));
vi.mock('@xterm/addon-web-links', () => ({ WebLinksAddon: class {} }));
vi.mock('@xterm/addon-webgl', () => ({
  WebglAddon: mocks.FakeWebglAddon,
}));
vi.mock('../../stores/bindings', () => ({
  GetTerminalReplay: mocks.GetTerminalReplay,
  WriteTerminal: mocks.WriteTerminal,
  ResizeTerminal: mocks.ResizeTerminal,
}));
vi.mock('../../utils/clipboard', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../utils/clipboard')>()),
  copyToClipboard: vi.fn(async () => true),
}));
vi.mock('../../stores/toast.svelte', () => ({ addToast: vi.fn(), addErrorToast: vi.fn() }));

function makeSummary(
  terminalID: string,
  dims: { rows?: number; cols?: number } = {},
): TerminalSessionSummary {
  return {
    terminalID,
    threadID: 'thread-1',
    shell: '/bin/bash',
    cwd: '/home/user',
    rows: dims.rows ?? 24,
    cols: dims.cols ?? 80,
    pid: 4242,
    startedAt: 0,
    running: true,
    exitCode: 0,
    exitReason: '',
  };
}

const enc = (text: string): Uint8Array => new TextEncoder().encode(text);

interface ReplayResult {
  data: string;
  fromSequence: number;
  throughSequence: number;
}

function findKeyFor(terminalID: string): string {
  return terminalFindKey('pane-test', terminalID);
}

// Mount TerminalBody with GetTerminalReplay parked on an unresolved promise so
// the test controls exactly when the replay round-trip completes — reproducing
// the window where a live `terminal:output` event arrives mid-hydrate.
async function mountWithPendingReplay(
  terminalID: string,
  dims: { rows?: number; cols?: number } = {},
) {
  const handle = createThreadTerminalState();
  handle.addTab(makeSummary(terminalID, dims));

  let resolveReplay!: (replay: ReplayResult) => void;
  let rejectReplay!: (reason: unknown) => void;
  mocks.GetTerminalReplay.mockReturnValueOnce(
    new Promise<ReplayResult>((resolve, reject) => {
      resolveReplay = resolve;
      rejectReplay = reject;
    }),
  );

  render(TerminalBody, { props: { handle, terminalID, paneId: 'pane-test', findKey: findKeyFor(terminalID) } });
  // Let onMount → hydrate() run up to the awaited GetTerminalReplay.
  await tick();
  await Promise.resolve();

  return { handle, resolveReplay, rejectReplay };
}

// hydrate() awaits a replay round-trip before draining buffered output. If the
// drain $effect is allowed to fire on output that lands during that await, two
// corruptions follow: (1) live output is written BEFORE the replay buffer, so
// the replay's cursor/clear control sequences re-apply on top of live state;
// (2) a chunk already covered by the replay snapshot (its live event in flight
// when GetTerminalReplay was captured) gets written by the effect before
// markReplayed can dedupe it — rendering those bytes twice. The hydrate gate
// keeps buffered output flowing through hydrate's own post-markReplayed drain.
describe('TerminalBody hydrate ordering', () => {
  // Set by the failure-path tests to silence + assert the error log; restored
  // in afterEach so a thrown assertion can't leak the spy into the next test.
  let consoleErrorSpy: MockInstance | null = null;

  beforeEach(() => {
    mocks.writes.length = 0;
    mocks.resizes.length = 0;
    mocks.timeline.length = 0;
    mocks.throwOn.clear();
    mocks.GetTerminalReplay.mockReset();
    mocks.WriteTerminal.mockClear();
    mocks.ResizeTerminal.mockClear();
  });

  afterEach(() => {
    consoleErrorSpy?.mockRestore();
    consoleErrorSpy = null;
  });

  it('sizes the grid to the backend dimensions before writing the replay', async () => {
    // Reopen a pane whose last-known PTY size (120x30) differs from xterm's
    // 80x24 default, so a missing pre-replay resize would be observable: the
    // provider's last frame was drawn for 120 cols, and writing it into a
    // default 80-col grid is exactly the close→reopen corruption.
    const { resolveReplay } = await mountWithPendingReplay('t-resize', { rows: 30, cols: 120 });

    resolveReplay({ data: btoa('REPLAY'), fromSequence: 0, throughSequence: 0 });
    await tick();
    await Promise.resolve();
    await tick();

    // The grid is resized to the summary's (cols, rows) — the width the provider
    // drew its last frame at — and that resize precedes the replay write.
    expect(mocks.resizes[0]).toEqual([120, 30]);
    expect(mocks.timeline).toEqual(['resize:120x30', 'write:REPLAY']);
  });

  it('writes the replay buffer before live output buffered during hydrate', async () => {
    const { handle, resolveReplay } = await mountWithPendingReplay('t1');

    // A live chunk emitted AFTER the replay snapshot (sequence 5 > the snapshot
    // watermark 3) arrives while the replay round-trip is still in flight — it
    // is genuinely new output, not covered by the replay.
    handle.appendOutput('t1', enc('LIVE'), 5);
    await tick();

    // Replay resolves only now — after the live chunk was already queued. It
    // covers (1, 3]; the live chunk (seq 5) is outside that range, so it must
    // drain on top of the replay buffer, never before it.
    resolveReplay({ data: btoa('REPLAY'), fromSequence: 1, throughSequence: 3 });
    await tick();
    await Promise.resolve();
    await tick();

    expect(mocks.writes).toEqual(['REPLAY', 'LIVE']);
  });

  it('drops replay-covered output queued during hydrate instead of double-writing it', async () => {
    const { handle, resolveReplay } = await mountWithPendingReplay('t2');

    // This chunk's sequence (2) falls inside the replay's proven-covered range
    // (1, 3] — its live `terminal:output` event was in flight when
    // GetTerminalReplay captured the buffer, so the same bytes are already in
    // the replay snapshot. markReplayed must drop it; it must never reach xterm
    // on its own, or the bytes render twice (once standalone, once in replay).
    handle.appendOutput('t2', enc('DUP'), 2);
    await tick();

    resolveReplay({ data: btoa('REPLAY'), fromSequence: 1, throughSequence: 3 });
    await tick();
    await Promise.resolve();
    await tick();

    // Only the replay write survives — the covered chunk (1 < seq 2 ≤ 3) was
    // deduped by markReplayed, not drained to xterm. Without the hydrate gate
    // the racing drain effect would have written 'DUP' before markReplayed
    // could drop it (the drain runs after markReplayed; the effect did not).
    expect(mocks.writes).toEqual(['REPLAY']);
  });

  it('drains output buffered during hydrate even when the replay round-trip fails', async () => {
    consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    const { handle, rejectReplay } = await mountWithPendingReplay('t3');

    // A live chunk lands while the replay round-trip is still in flight.
    handle.appendOutput('t3', enc('LIVE'), 5);
    await tick();

    // GetTerminalReplay rejects. hydrate()'s catch logs and falls through to the
    // drain, which opens the gate — the buffered chunk must still reach xterm. A
    // failed replay that left the gate shut would strand this output forever:
    // hydrate() runs un-awaited, so the rejection would be silent.
    rejectReplay(new Error('replay unavailable'));
    await tick();
    await Promise.resolve();
    await tick();

    expect(mocks.writes).toEqual(['LIVE']);
    // Surfaced, not swallowed.
    expect(consoleErrorSpy).toHaveBeenCalled();
  });

  it('opens the drain gate even if a buffered write throws, so later output still renders', async () => {
    consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    const { handle, resolveReplay } = await mountWithPendingReplay('t4');

    // The first buffered chunk throws when written. Seq 5 > throughSequence 3, so
    // markReplayed keeps it and it actually reaches xterm.write() in the drain.
    mocks.throwOn.add('BAD');
    handle.appendOutput('t4', enc('BAD'), 5);
    await tick();

    resolveReplay({ data: btoa('REPLAY'), fromSequence: 1, throughSequence: 3 });
    await tick();
    await Promise.resolve();
    await tick();

    // REPLAY wrote; BAD threw and was logged+skipped, not aborting the drain.
    expect(mocks.writes).toEqual(['REPLAY']);
    expect(consoleErrorSpy).toHaveBeenCalled();

    // The throw did NOT leave the gate shut: a later live chunk drains through the
    // now-open $effect. Without the per-write guard the throw would reject
    // hydrate() before `hydrated = true`, stranding this chunk (and all future
    // output) forever.
    handle.appendOutput('t4', enc('AFTER'), 6);
    await tick();
    await Promise.resolve();

    expect(mocks.writes).toEqual(['REPLAY', 'AFTER']);
  });
});

// The xterm custom key handler decides per-keydown whether a chord should
// bubble to the app (pane navigation) or be written to the PTY. The escape
// decision itself lives in eventEscapesTerminalToCommand (mocked here, unit-
// tested in keybindings.svelte.test.ts); this asserts the handler's wiring.
describe('TerminalBody find', () => {
  beforeEach(() => {
    mocks.writes.length = 0;
    mocks.timeline.length = 0;
    mocks.GetTerminalReplay.mockReset();
  });

  async function settle(): Promise<void> {
    await tick();
    await Promise.resolve();
    await tick();
  }

  it('registers under its find key once the replay and drained output are parsed, and searches an open query there', async () => {
    const key = findKeyFor('t-find');
    // The bar was open with a query when the previous body for this tab went.
    const release = registerPaneFindProvider(key, { noun: 'terminal', result: { count: 0, current: -1, pending: false }, search: () => {}, clear: () => {} });
    openPaneFind(key);
    setPaneFindQuery(key, 'needle');
    release();

    const { handle, resolveReplay } = await mountWithPendingReplay('t-find');
    handle.appendOutput('t-find', enc('LIVE'), 1);
    expect(getPaneFindProvider(key)).toBeNull();
    resolveReplay({ data: btoa('REPLAY'), fromSequence: 0, throughSequence: 0 });
    await settle();
    // Written, not yet parsed: a search now would find an empty buffer.
    expect(mocks.timeline).toEqual(['resize:80x24', 'write:REPLAY', 'write:LIVE']);
    expect(getPaneFindProvider(key)).toBeNull();

    await vi.waitFor(() => expect(getPaneFindProvider(key)?.noun).toBe('terminal'));
    expect(mocks.timeline).toEqual(['resize:80x24', 'write:REPLAY', 'write:LIVE', 'parsed', 'paint']);
    expect(getPaneFindProvider(key)?.result).toMatchObject({ count: 1, current: 0 });
  });

  it('registers after the fit when hydrate wrote nothing', async () => {
    const key = findKeyFor('t-find-empty');
    const { resolveReplay } = await mountWithPendingReplay('t-find-empty');
    resolveReplay({ data: '', fromSequence: 0, throughSequence: 0 });
    await vi.waitFor(() => expect(getPaneFindProvider(key)?.noun).toBe('terminal'));
    expect(mocks.timeline).not.toContain('parsed');
  });

  it('repaints its matches when the theme changes', async () => {
    const key = findKeyFor('t-find-theme');
    const { resolveReplay } = await mountWithPendingReplay('t-find-theme');
    resolveReplay({ data: '', fromSequence: 0, throughSequence: 0 });
    await vi.waitFor(() => expect(getPaneFindProvider(key)).not.toBeNull());
    openPaneFind(key);
    setPaneFindQuery(key, 'needle');
    mocks.timeline.length = 0;
    try {
      setResolvedThemeForTest('light');
      await settle();
      expect(mocks.timeline).toEqual(['unpaint', 'paint']);
    } finally {
      setResolvedThemeForTest('dark');
    }
  });

  it('clears its matches and unregisters before the xterm is disposed', async () => {
    const key = findKeyFor('t-find-2');
    const { resolveReplay } = await mountWithPendingReplay('t-find-2');
    resolveReplay({ data: '', fromSequence: 0, throughSequence: 0 });
    await vi.waitFor(() => expect(getPaneFindProvider(key)).not.toBeNull());
    openPaneFind(key);
    setPaneFindQuery(key, 'needle');
    mocks.timeline.length = 0;

    cleanup();

    expect(mocks.timeline).toEqual(['unpaint', 'dispose']);
    expect(getPaneFindProvider(key)).toBeNull();
  });
});

describe('TerminalBody pane-nav key handler', () => {
  beforeEach(() => {
    mocks.GetTerminalReplay.mockReset();
    vi.mocked(eventEscapesTerminalToCommand).mockReset();
    vi.mocked(eventEscapesTerminalToCommand).mockReturnValue(false);
  });

  it('leaves a wheel something already claimed to it (Ctrl+wheel zoom) and keeps the rest', async () => {
    const { resolveReplay } = await mountWithPendingReplay('t-wheel');
    resolveReplay({ data: '', fromSequence: 0, throughSequence: 0 });
    await tick();
    const handler = mocks.getLastTerminal()?.wheelEventHandler;
    expect(handler).toBeTypeOf('function');
    expect(handler!({ defaultPrevented: true } as WheelEvent)).toBe(false);
    expect(handler!({ defaultPrevented: false } as WheelEvent)).toBe(true);
  });

  it('bubbles an escaping chord (false) and keeps every other key for the PTY (true)', async () => {
    const { resolveReplay } = await mountWithPendingReplay('t-keys');
    resolveReplay({ data: '', fromSequence: 0, throughSequence: 0 });
    await tick();

    const handler = mocks.getLastTerminal()?.keyEventHandler;
    expect(handler).toBeTypeOf('function');
    const keydown = (key: string): KeyboardEvent => ({ type: 'keydown', key }) as KeyboardEvent;

    // Non-keydown events (keyup/keypress) are always left to xterm → the PTY,
    // without even consulting the predicate.
    expect(handler!({ type: 'keyup', key: 'h' } as KeyboardEvent)).toBe(true);
    expect(vi.mocked(eventEscapesTerminalToCommand)).not.toHaveBeenCalled();

    // keydown matching an escaping command → false: xterm skips its own
    // handling (no PTY write, no preventDefault) so the event bubbles to the app.
    vi.mocked(eventEscapesTerminalToCommand).mockReturnValue(true);
    expect(handler!(keydown('h'))).toBe(false);

    // keydown for anything else → true: xterm writes it to the PTY as usual.
    vi.mocked(eventEscapesTerminalToCommand).mockReturnValue(false);
    expect(handler!(keydown('x'))).toBe(true);
  });
});

// Shift+Enter is special-cased ahead of the escape predicate: it writes a
// newline (LF) to the PTY and fully consumes the event, instead of letting
// xterm send its default carriage-return submit. LF is what Claude Code /
// Codex read as "newline, don't submit" (= Ctrl+J); at a bare shell it is
// accept-line, identical to the CR it replaces.
describe('TerminalBody Shift+Enter newline', () => {
  beforeEach(() => {
    mocks.GetTerminalReplay.mockReset();
    mocks.WriteTerminal.mockClear();
    vi.mocked(eventEscapesTerminalToCommand).mockReset();
    vi.mocked(eventEscapesTerminalToCommand).mockReturnValue(false);
  });

  function enterEvent(over: Partial<KeyboardEvent>): KeyboardEvent {
    return {
      type: 'keydown',
      key: 'Enter',
      shiftKey: false,
      ctrlKey: false,
      altKey: false,
      metaKey: false,
      preventDefault: vi.fn(),
      stopPropagation: vi.fn(),
      ...over,
    } as unknown as KeyboardEvent;
  }

  it('writes a single LF and consumes the event on bare Shift+Enter', async () => {
    const { resolveReplay } = await mountWithPendingReplay('t-se');
    resolveReplay({ data: '', fromSequence: 0, throughSequence: 0 });
    await tick();
    mocks.WriteTerminal.mockClear();

    const handler = mocks.getLastTerminal()?.keyEventHandler;
    expect(handler).toBeTypeOf('function');

    const event = enterEvent({ shiftKey: true });
    // false → xterm must NOT also send its default CR.
    expect(handler!(event)).toBe(false);
    // Consumed: no stray textarea newline (preventDefault), no bubble to the
    // app's window keydown handler (stopPropagation).
    expect(event.preventDefault).toHaveBeenCalledOnce();
    expect(event.stopPropagation).toHaveBeenCalledOnce();
    // Exactly one LF, encoded the same way onData encodes keystrokes.
    expect(mocks.WriteTerminal).toHaveBeenCalledTimes(1);
    expect(mocks.WriteTerminal).toHaveBeenCalledWith('t-se', encodeTerminalInput('\n'));
    // The escape predicate is never consulted — the chord short-circuits it.
    expect(vi.mocked(eventEscapesTerminalToCommand)).not.toHaveBeenCalled();
  });

  it('leaves plain Enter and modifier-combined Enter to the PTY', async () => {
    const { resolveReplay } = await mountWithPendingReplay('t-se2');
    resolveReplay({ data: '', fromSequence: 0, throughSequence: 0 });
    await tick();
    mocks.WriteTerminal.mockClear();

    const handler = mocks.getLastTerminal()?.keyEventHandler;
    expect(handler).toBeTypeOf('function');

    // Plain Enter → xterm owns it (default CR submit); no custom write.
    expect(handler!(enterEvent({}))).toBe(true);
    // Ctrl+Shift+Enter is NOT the bare chord — it falls through so
    // mod+shift+enter (sidebar.cursor.openInNewPane) isn't stolen.
    expect(handler!(enterEvent({ shiftKey: true, ctrlKey: true }))).toBe(true);
    // Alt+Shift+Enter and Meta+Shift+Enter likewise fall through.
    expect(handler!(enterEvent({ shiftKey: true, altKey: true }))).toBe(true);
    expect(handler!(enterEvent({ shiftKey: true, metaKey: true }))).toBe(true);

    expect(mocks.WriteTerminal).not.toHaveBeenCalled();
  });
});

describe('TerminalBody input ordering', () => {
  beforeEach(() => {
    mocks.GetTerminalReplay.mockReset();
    mocks.WriteTerminal.mockReset();
  });

  it('waits for the in-flight write before sending later keystrokes', async () => {
    let resolveFirst!: () => void;
    const firstWrite = new Promise<void>((resolve) => {
      resolveFirst = resolve;
    });
    mocks.WriteTerminal
      .mockReturnValueOnce(firstWrite)
      .mockResolvedValue(undefined);

    const { resolveReplay } = await mountWithPendingReplay('t-ordered-input');
    resolveReplay({ data: '', fromSequence: 0, throughSequence: 0 });
    await tick();
    await Promise.resolve();

    const handler = mocks.getLastTerminal()?.dataHandler;
    expect(handler).toBeTypeOf('function');
    handler!('a');
    handler!('b');

    expect(mocks.WriteTerminal).toHaveBeenCalledTimes(1);
    expect(mocks.WriteTerminal).toHaveBeenCalledWith(
      't-ordered-input',
      encodeTerminalInput('a'),
    );

    resolveFirst();
    await firstWrite;
    await Promise.resolve();

    expect(mocks.WriteTerminal).toHaveBeenCalledTimes(2);
    expect(mocks.WriteTerminal).toHaveBeenLastCalledWith(
      't-ordered-input',
      encodeTerminalInput('b'),
    );
  });
});

// Copy/paste are handled locally in the widget, ahead of the escape predicate,
// using the platform clipboard chord (Ctrl+Shift+C/V on this non-mac harness;
// the per-platform chord rules are unit-tested in terminalKeys.test.ts). These
// assert the handler's wiring: selection → copyToClipboard, clipboard →
// term.paste, plain Ctrl+C left for the PTY, and a loud toast on read failure.
describe('TerminalBody copy/paste', () => {
  let consoleErrorSpy: MockInstance | null = null;
  const readText = vi.fn(async () => '');

  beforeEach(() => {
    mocks.GetTerminalReplay.mockReset();
    vi.mocked(eventEscapesTerminalToCommand).mockReset();
    vi.mocked(eventEscapesTerminalToCommand).mockReturnValue(false);
    vi.mocked(copyToClipboard).mockReset();
    vi.mocked(copyToClipboard).mockResolvedValue(true);
    vi.mocked(addToast).mockReset();
    vi.mocked(addErrorToast).mockReset();
    readText.mockReset();
    readText.mockResolvedValue('');
    Object.defineProperty(globalThis.navigator, 'clipboard', {
      value: { readText },
      configurable: true,
      writable: true,
    });
  });

  afterEach(() => {
    consoleErrorSpy?.mockRestore();
    consoleErrorSpy = null;
  });

  function clip(over: Partial<KeyboardEvent>): KeyboardEvent {
    return {
      type: 'keydown',
      key: 'c',
      ctrlKey: false,
      shiftKey: false,
      altKey: false,
      metaKey: false,
      preventDefault: vi.fn(),
      stopPropagation: vi.fn(),
      ...over,
    } as unknown as KeyboardEvent;
  }

  async function handlerFor(id: string) {
    const { resolveReplay } = await mountWithPendingReplay(id);
    resolveReplay({ data: '', fromSequence: 0, throughSequence: 0 });
    await tick();
    const term = mocks.getLastTerminal()!;
    const handler = term.keyEventHandler!;
    return { term, handler };
  }

  it('copies the selection on Ctrl+Shift+C and fully consumes the event', async () => {
    const { term, handler } = await handlerFor('t-copy');
    term.selection = 'hello world';
    const event = clip({ key: 'c', ctrlKey: true, shiftKey: true });
    expect(handler(event)).toBe(false);
    expect(event.preventDefault).toHaveBeenCalledOnce();
    expect(event.stopPropagation).toHaveBeenCalledOnce();
    expect(vi.mocked(copyToClipboard)).toHaveBeenCalledWith('hello world');
    // Consumed before the escape predicate — never bubbles to the app.
    expect(vi.mocked(eventEscapesTerminalToCommand)).not.toHaveBeenCalled();
  });

  it('toasts when the copy fails (clipboard unavailable) and keeps the highlight so the user can retry', async () => {
    vi.mocked(copyToClipboard).mockResolvedValue(false);
    const { term, handler } = await handlerFor('t-copy-fail');
    term.selection = 'hello world';
    const event = clip({ key: 'c', ctrlKey: true, shiftKey: true });
    expect(handler(event)).toBe(false);
    expect(vi.mocked(copyToClipboard)).toHaveBeenCalledWith('hello world');
    // copyToClipboard resolves false on a microtask; let the .then flush.
    await Promise.resolve();
    await Promise.resolve();
    expect(vi.mocked(addToast)).toHaveBeenCalledWith(
      'error',
      expect.stringContaining('Copy failed'),
    );
    expect(term.selection).toBe('hello world');
  });

  it('consumes Ctrl+Shift+C with no selection but copies nothing', async () => {
    const { term, handler } = await handlerFor('t-copy-empty');
    term.selection = '';
    const event = clip({ key: 'c', ctrlKey: true, shiftKey: true });
    expect(handler(event)).toBe(false);
    expect(event.preventDefault).toHaveBeenCalledOnce();
    expect(vi.mocked(copyToClipboard)).not.toHaveBeenCalled();
  });

  it('leaves plain Ctrl+C with NO selection for the PTY (SIGINT)', async () => {
    const { term, handler } = await handlerFor('t-sigint');
    term.selection = '';
    const event = clip({ key: 'c', ctrlKey: true, shiftKey: false });
    // Not a copy without a selection → straight to the PTY, never the
    // escape predicate.
    expect(handler(event)).toBe(true);
    expect(event.preventDefault).not.toHaveBeenCalled();
    expect(vi.mocked(copyToClipboard)).not.toHaveBeenCalled();
    expect(vi.mocked(eventEscapesTerminalToCommand)).not.toHaveBeenCalled();
  });

  it('plain Ctrl+C over a selection copies it, clears the highlight and never reaches the PTY', async () => {
    const { term, handler } = await handlerFor('t-ctrl-c-copy');
    term.selection = 'picked';
    const event = clip({ key: 'c', ctrlKey: true, shiftKey: false });
    expect(handler(event)).toBe(false);
    expect(event.preventDefault).toHaveBeenCalledOnce();
    expect(event.stopPropagation).toHaveBeenCalledOnce();
    expect(vi.mocked(copyToClipboard)).toHaveBeenCalledWith('picked');
    await Promise.resolve();
    await Promise.resolve();
    // Highlight dropped → the NEXT Ctrl+C is a SIGINT again.
    expect(term.selection).toBe('');
    const again = clip({ key: 'c', ctrlKey: true, shiftKey: false });
    expect(handler(again)).toBe(true);
  });

  it('Ctrl+Insert copies and Shift+Insert pastes', async () => {
    readText.mockResolvedValue('ins');
    const { term, handler } = await handlerFor('t-insert');
    term.selection = 'sel';
    expect(handler(clip({ key: 'Insert', ctrlKey: true }))).toBe(false);
    expect(vi.mocked(copyToClipboard)).toHaveBeenCalledWith('sel');
    expect(handler(clip({ key: 'Insert', shiftKey: true }))).toBe(false);
    await Promise.resolve();
    await Promise.resolve();
    expect(term.pastes).toEqual(['ins']);
  });

  it('releases the font-zoom chords to the window without touching the PTY', async () => {
    const { handler } = await handlerFor('t-zoom');
    for (const key of ['=', '-', '0']) {
      const event = clip({ key, ctrlKey: true });
      // false = xterm skips it; no preventDefault so it bubbles to zoom.ts.
      expect(handler(event)).toBe(false);
      expect(event.preventDefault).not.toHaveBeenCalled();
      expect(event.stopPropagation).not.toHaveBeenCalled();
    }
    expect(vi.mocked(eventEscapesTerminalToCommand)).not.toHaveBeenCalled();
  });

  it('pastes clipboard text through term.paste on Ctrl+Shift+V', async () => {
    readText.mockResolvedValue('clip text');
    const { term, handler } = await handlerFor('t-paste');
    const event = clip({ key: 'v', ctrlKey: true, shiftKey: true });
    expect(handler(event)).toBe(false);
    expect(event.preventDefault).toHaveBeenCalledOnce();
    expect(event.stopPropagation).toHaveBeenCalledOnce();
    // readText resolves on a microtask; let the chain flush.
    await Promise.resolve();
    await Promise.resolve();
    expect(term.pastes).toEqual(['clip text']);
  });

  it('surfaces a paste failure with a toast and pastes nothing', async () => {
    consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    const failure = new Error('clipboard denied');
    readText.mockRejectedValue(failure);
    const { term, handler } = await handlerFor('t-paste-fail');
    const event = clip({ key: 'v', ctrlKey: true, shiftKey: true });
    expect(handler(event)).toBe(false);
    await Promise.resolve();
    await Promise.resolve();
    expect(term.pastes).toEqual([]);
    expect(vi.mocked(addErrorToast)).toHaveBeenCalledWith(
      expect.stringContaining('Paste failed'),
      failure,
    );
    expect(consoleErrorSpy).toHaveBeenCalled();
  });

  it('does not paste after the widget is destroyed (unmount before readText resolves)', async () => {
    // Hold the clipboard read open so we can unmount between the chord and the
    // resolve — the handler's `!destroyed` guard must drop the late paste so a
    // disposed xterm is never written to.
    let deliver: (text: string) => void = () => {};
    readText.mockReturnValue(
      new Promise<string>((resolve) => {
        deliver = resolve;
      }),
    );
    const { term, handler } = await handlerFor('t-paste-after-destroy');
    const event = clip({ key: 'v', ctrlKey: true, shiftKey: true });
    expect(handler(event)).toBe(false);
    // Unmount (onDestroy flips `destroyed`) BEFORE the read resolves.
    cleanup();
    deliver('late paste');
    await Promise.resolve();
    await Promise.resolve();
    expect(term.pastes).toEqual([]);
  });

  // Right-click is VS Code's `copyPaste`: copy (and drop the highlight) when
  // there is a selection, otherwise paste. The webview context menu never
  // shows for either.
  describe('right-click', () => {
    function mountFor(id: string) {
      const mount = document.querySelector<HTMLElement>(`[data-testid="terminal-body-${id}"] > div`);
      expect(mount).toBeTruthy();
      return mount!;
    }

    function rightClick(mount: HTMLElement): boolean {
      const event = new MouseEvent('contextmenu', { bubbles: true, cancelable: true });
      mount.dispatchEvent(event);
      return event.defaultPrevented;
    }

    it('without a selection pastes the clipboard', async () => {
      readText.mockResolvedValue('from clipboard');
      const { term } = await handlerFor('t-rc-paste');
      expect(rightClick(mountFor('t-rc-paste'))).toBe(true);
      expect(vi.mocked(copyToClipboard)).not.toHaveBeenCalled();
      await Promise.resolve();
      await Promise.resolve();
      expect(term.pastes).toEqual(['from clipboard']);
    });

    it('with a selection copies it, clears the highlight and suppresses the menu, so a second right-click pastes', async () => {
      readText.mockResolvedValue('next');
      const { term } = await handlerFor('t-rc-twice');
      const mount = mountFor('t-rc-twice');
      term.selection = 'first';
      expect(rightClick(mount)).toBe(true);
      expect(vi.mocked(copyToClipboard)).toHaveBeenCalledWith('first');
      expect(readText).not.toHaveBeenCalled();
      await Promise.resolve();
      await Promise.resolve();
      expect(term.selection).toBe('');
      rightClick(mount);
      await Promise.resolve();
      await Promise.resolve();
      expect(vi.mocked(copyToClipboard)).toHaveBeenCalledTimes(1);
      expect(term.pastes).toEqual(['next']);
    });

    // Under compact a `contextmenu` is the long-press bridge's synthetic
    // event: a held finger must neither paste nor be swallowed (nothing
    // prevented, so the engine keeps its own touch selection).
    it('under compact neither pastes nor suppresses the event', async () => {
      setCompactLayoutForTest(true);
      try {
        readText.mockResolvedValue('held');
        const { term } = await handlerFor('t-rc-compact');
        expect(rightClick(mountFor('t-rc-compact'))).toBe(false);
        await Promise.resolve();
        await Promise.resolve();
        expect(readText).not.toHaveBeenCalled();
        expect(vi.mocked(copyToClipboard)).not.toHaveBeenCalled();
        expect(term.pastes).toEqual([]);
      } finally {
        setCompactLayoutForTest(false);
      }
    });
  });

  // A plain-HTTP remote page has no navigator.clipboard at all. Reading
  // `.readText` off undefined must land on the same toast as a rejected
  // read, not escape the event handler as an uncaught TypeError.
  it('toasts when the clipboard API is absent instead of throwing', async () => {
    consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    Object.defineProperty(globalThis.navigator, 'clipboard', {
      value: undefined,
      configurable: true,
      writable: true,
    });
    const { term, handler } = await handlerFor('t-paste-no-api');
    const event = clip({ key: 'v', ctrlKey: true, shiftKey: true });
    expect(() => handler(event)).not.toThrow();
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
    expect(term.pastes).toEqual([]);
    expect(vi.mocked(addErrorToast)).toHaveBeenCalledWith(
      expect.stringContaining('Paste failed'),
      expect.objectContaining({ message: 'clipboard unavailable on this connection' }),
    );
  });
});

describe('TerminalBody app integration', () => {
  beforeEach(() => {
    mocks.GetTerminalReplay.mockReset();
  });

  async function mounted(id: string) {
    const { handle, resolveReplay } = await mountWithPendingReplay(id);
    resolveReplay({ data: '', fromSequence: 0, throughSequence: 0 });
    await tick();
    return { handle, term: mocks.getLastTerminal()! };
  }

  it('builds with the app font size and follows the setting live', async () => {
    applySettingsSnapshot({ fontSize: 15 });
    const { term } = await mounted('t-font');
    expect(term.options.fontSize).toBe(15);
    applySettingsSnapshot({ fontSize: 17 });
    await tick();
    expect(term.options.fontSize).toBe(17);
  });

  it('terminal.clear reaches the mounted xterm through the handle, and not after unmount', async () => {
    const { handle, term } = await mounted('t-clear');
    expect(handle.clearActive()).toBe(true);
    expect(term.clears).toBe(1);
    cleanup();
    expect(handle.clearActive()).toBe(false);
    expect(term.clears).toBe(1);
  });
});

// The compact (phone) layout docks a key row under the terminal for the keys a
// soft keyboard cannot produce. It presses through term.input, so its bytes
// land on the SAME onData path a typed key takes — one PTY writer, and one
// place sticky Ctrl applies (which is why a soft-keyboard letter is converted
// too, not just a key-row one).
describe('TerminalBody compact key row', () => {
  beforeEach(() => {
    mocks.GetTerminalReplay.mockReset();
    mocks.WriteTerminal.mockReset();
    mocks.WriteTerminal.mockResolvedValue(undefined);
    vi.mocked(eventEscapesTerminalToCommand).mockReset();
    vi.mocked(eventEscapesTerminalToCommand).mockReturnValue(false);
  });

  afterEach(() => {
    cleanup();
    setCompactLayoutForTest(false);
  });

  async function mountCompact(id: string) {
    setCompactLayoutForTest(true);
    const { resolveReplay } = await mountWithPendingReplay(id);
    resolveReplay({ data: '', fromSequence: 0, throughSequence: 0 });
    await tick();
    await Promise.resolve();
    await tick();
    mocks.WriteTerminal.mockClear();
    return { term: mocks.getLastTerminal()! };
  }

  function key(id: string): HTMLButtonElement {
    return screen.getByTestId(`terminal-key-${id}`) as HTMLButtonElement;
  }

  // Each press has to settle its queued write before the next one is dequeued
  // (the input writer serializes on the in-flight WriteTerminal).
  async function flushWrites(): Promise<void> {
    await Promise.resolve();
    await Promise.resolve();
    await tick();
  }

  it('does not render the key row outside compact layout', async () => {
    const { resolveReplay } = await mountWithPendingReplay('t-row-desktop');
    resolveReplay({ data: '', fromSequence: 0, throughSequence: 0 });
    await tick();
    expect(screen.queryByTestId('terminal-key-row')).toBeNull();
  });

  it('renders the key row under compact layout', async () => {
    await mountCompact('t-row-compact');
    expect(screen.queryByTestId('terminal-key-row')).not.toBeNull();
  });

  it('writes each key through the keyboard input path, not a second writer', async () => {
    await mountCompact('t-row-bytes');
    for (const [id, data] of [
      ['esc', '\x1b'],
      ['tab', '\t'],
      ['up', '\x1b[A'],
      ['down', '\x1b[B'],
      ['left', '\x1b[D'],
      ['right', '\x1b[C'],
      ['dash', '-'],
      ['slash', '/'],
      ['pipe', '|'],
      ['tilde', '~'],
    ] as const) {
      mocks.WriteTerminal.mockClear();
      key(id).click();
      await flushWrites();
      // Exactly one write: the press entered via term.input, fired onData once,
      // and the existing input queue carried it.
      expect(mocks.WriteTerminal).toHaveBeenCalledTimes(1);
      expect(mocks.WriteTerminal).toHaveBeenCalledWith(
        't-row-bytes',
        encodeTerminalInput(data),
      );
    }
  });

  it('Paste reads the clipboard through the widget paste route', async () => {
    const readText = vi.fn(async () => 'from row');
    Object.defineProperty(globalThis.navigator, 'clipboard', {
      value: { readText },
      configurable: true,
      writable: true,
    });
    const { term } = await mountCompact('t-row-paste');
    key('paste').click();
    await Promise.resolve();
    await Promise.resolve();
    expect(readText).toHaveBeenCalledTimes(1);
    // term.paste, so bracketed-paste mode and the onData gate apply; the row
    // never writes bytes of its own.
    expect(term.pastes).toEqual(['from row']);
  });

  it('arms Ctrl without writing anything and shows it as pressed', async () => {
    await mountCompact('t-ctrl-arm');
    expect(key('ctrl').getAttribute('aria-pressed')).toBe('false');

    key('ctrl').click();
    await tick();

    expect(key('ctrl').getAttribute('aria-pressed')).toBe('true');
    // A modifier emits no bytes on its own.
    expect(mocks.WriteTerminal).not.toHaveBeenCalled();
  });

  it('converts a soft-keyboard letter arriving via onData and then disarms', async () => {
    const { term } = await mountCompact('t-ctrl-onData');
    key('ctrl').click();
    await tick();

    // The phone keyboard's own 'c' reaches xterm, not the key row — sticky Ctrl
    // has to catch it there, which is why the conversion lives on the input
    // path rather than on the button.
    term.dataHandler!('c');
    await flushWrites();
    expect(mocks.WriteTerminal).toHaveBeenCalledWith('t-ctrl-onData', encodeTerminalInput('\x03'));
    expect(key('ctrl').getAttribute('aria-pressed')).toBe('false');

    // The arm is spent: the next letter is literal again.
    mocks.WriteTerminal.mockClear();
    term.dataHandler!('c');
    await flushWrites();
    expect(mocks.WriteTerminal).toHaveBeenCalledWith('t-ctrl-onData', encodeTerminalInput('c'));
  });

  it('spends the arm on a key-row press that has no control code', async () => {
    await mountCompact('t-ctrl-literal');
    key('ctrl').click();
    await tick();

    key('slash').click();
    await flushWrites();

    expect(mocks.WriteTerminal).toHaveBeenCalledWith('t-ctrl-literal', encodeTerminalInput('/'));
    expect(key('ctrl').getAttribute('aria-pressed')).toBe('false');
  });

  it('leaves an arrow sequence intact while spending the arm', async () => {
    await mountCompact('t-ctrl-arrow');
    key('ctrl').click();
    await tick();

    key('up').click();
    await flushWrites();

    expect(mocks.WriteTerminal).toHaveBeenCalledWith(
      't-ctrl-arrow',
      encodeTerminalInput('\x1b[A'),
    );
    expect(key('ctrl').getAttribute('aria-pressed')).toBe('false');
  });

  it('disarms when Ctrl is pressed a second time', async () => {
    const { term } = await mountCompact('t-ctrl-toggle');
    key('ctrl').click();
    await tick();
    key('ctrl').click();
    await tick();

    expect(key('ctrl').getAttribute('aria-pressed')).toBe('false');
    term.dataHandler!('c');
    await flushWrites();
    // Disarmed, so 'c' is the literal letter — never SIGINT.
    expect(mocks.WriteTerminal).toHaveBeenCalledWith('t-ctrl-toggle', encodeTerminalInput('c'));
  });

  it('keeps focus on the terminal across a key-row press', async () => {
    const { term } = await mountCompact('t-row-focus');
    term.focus();
    expect(document.activeElement).toBe(term.textarea);

    // The press sequence a real tap produces. Cancelling pointerdown is what
    // stops the browser moving focus to the button (and, on a phone, dismissing
    // the soft keyboard).
    const button = key('slash');
    const down = new PointerEvent('pointerdown', { bubbles: true, cancelable: true });
    button.dispatchEvent(down);
    expect(down.defaultPrevented).toBe(true);
    button.click();
    await flushWrites();

    expect(document.activeElement).toBe(term.textarea);
    expect(mocks.WriteTerminal).toHaveBeenCalledWith('t-row-focus', encodeTerminalInput('/'));
  });
});

// Keyboard focus in the terminal's find bar: nothing the reader does reaches
// the PTY. The bar is the shared one, mounted beside the body as the surface
// mounts it.
describe('TerminalBody with its find bar focused', () => {
  const readText = vi.fn(async () => '');

  beforeEach(() => {
    mocks.GetTerminalReplay.mockReset();
    mocks.WriteTerminal.mockReset();
    mocks.WriteTerminal.mockResolvedValue(undefined);
    vi.mocked(eventEscapesTerminalToCommand).mockReset();
    vi.mocked(eventEscapesTerminalToCommand).mockReturnValue(false);
    readText.mockReset();
    readText.mockResolvedValue('');
    Object.defineProperty(globalThis.navigator, 'clipboard', {
      value: { readText },
      configurable: true,
      writable: true,
    });
  });

  afterEach(() => {
    cleanup();
    setCompactLayoutForTest(false);
  });

  async function mountWithBar(id: string, compact: boolean) {
    setCompactLayoutForTest(compact);
    const findKey = findKeyFor(id);
    const { resolveReplay } = await mountWithPendingReplay(id);
    render(PaneFindBar, {
      props: { paneId: findKey, title: 'Terminal', fallbackFocus: () => mocks.getLastTerminal()?.textarea ?? null },
    });
    resolveReplay({ data: '', fromSequence: 0, throughSequence: 0 });
    await vi.waitFor(() => expect(getPaneFindProvider(findKey)).not.toBeNull());
    openPaneFind(findKey);
    await tick();
    const input = screen.getByTestId('pane-find-input') as HTMLInputElement;
    expect(document.activeElement).toBe(input);
    mocks.WriteTerminal.mockClear();
    return { findKey, input, term: mocks.getLastTerminal()! };
  }

  function key(id: string): HTMLButtonElement {
    return screen.getByTestId(`terminal-key-${id}`) as HTMLButtonElement;
  }

  async function flushWrites(): Promise<void> {
    await Promise.resolve();
    await Promise.resolve();
    await tick();
  }

  it('the key row types characters into the query and Esc closes the bar, writing nothing', async () => {
    const { findKey, input, term } = await mountWithBar('t-bar-keys', true);
    await fireEvent.input(input, { target: { value: 'ab' } });
    input.setSelectionRange(1, 1);
    key('slash').click();
    await flushWrites();
    expect(input.value).toBe('a/b');
    input.setSelectionRange(2, 2);
    key('tilde').click();
    await flushWrites();
    expect(input.value).toBe('a/~b');
    expect(getPaneFind(findKey)?.query).toBe('a/~b');
    expect(document.activeElement).toBe(input);

    for (const id of ['tab', 'up', 'down', 'left', 'right', 'ctrl']) {
      expect(key(id).getAttribute('aria-disabled')).toBe('true');
      key(id).click();
    }
    await flushWrites();
    expect(input.value).toBe('a/~b');
    expect(key('ctrl').getAttribute('aria-pressed')).toBe('false');
    expect(key('esc').getAttribute('aria-disabled')).toBe('false');

    key('esc').click();
    await flushWrites();
    await tick();
    expect(isPaneFindOpen(findKey)).toBe(false);
    expect(mocks.WriteTerminal).not.toHaveBeenCalled();
    // Focus returns to the terminal, and the row is the terminal's again.
    expect(document.activeElement).toBe(term.textarea);
    expect(key('up').getAttribute('aria-disabled')).toBe('false');
    key('esc').click();
    await flushWrites();
    expect(mocks.WriteTerminal).toHaveBeenCalledWith('t-bar-keys', encodeTerminalInput('\x1b'));
  });

  it('the key row\'s Paste pastes into the query, not the PTY', async () => {
    readText.mockResolvedValue('clip');
    const { findKey, input, term } = await mountWithBar('t-bar-paste', true);
    key('paste').click();
    await vi.waitFor(() => expect(input.value).toBe('clip'));
    expect(getPaneFind(findKey)?.query).toBe('clip');
    expect(term.pastes).toEqual([]);
    expect(mocks.WriteTerminal).not.toHaveBeenCalled();
  });

  it('drops a paste chord whose clipboard read finishes after focus moved to the bar', async () => {
    let answer!: (text: string) => void;
    readText.mockReturnValue(new Promise<string>((resolve) => { answer = resolve; }));
    const { input, term } = await mountWithBar('t-bar-chord', false);
    term.textarea!.focus();
    term.keyEventHandler!({
      type: 'keydown', key: 'v', ctrlKey: true, shiftKey: true, altKey: false, metaKey: false,
      preventDefault: vi.fn(), stopPropagation: vi.fn(),
    } as unknown as KeyboardEvent);
    input.focus();
    answer('rm -rf ~');
    await flushWrites();
    expect(term.pastes).toEqual([]);
  });

  it('keeps the program\'s own replies flowing while the bar holds focus', async () => {
    const { term } = await mountWithBar('t-bar-reply', false);
    // xterm answers a cursor-position query through onData.
    term.dataHandler!('\x1b[5;1R');
    await flushWrites();
    expect(mocks.WriteTerminal).toHaveBeenCalledWith('t-bar-reply', encodeTerminalInput('\x1b[5;1R'));
  });
});

describe('TerminalBody transport gap recovery', () => {
  const encoder = new TextEncoder();

  function renderGapTerminal(handle: ReturnType<typeof createThreadTerminalState>, terminalID: string, paneId: string) {
    return render(TerminalBody, {
      props: {
        handle,
        terminalID,
        paneId,
        findKey: terminalFindKey(paneId, terminalID),
      },
    });
  }

  async function flushMicrotasks(rounds = 8): Promise<void> {
    for (let i = 0; i < rounds; i += 1) await Promise.resolve();
  }

  beforeEach(() => {
    mocks.writes.length = 0;
    mocks.timeline.length = 0;
    vi.clearAllMocks();
  });

  afterEach(() => {
    cleanup();
  });

  it('replays a mounted terminal in stream order on a terminal:output transport gap', async () => {
    const handle = createThreadTerminalState();
    handle.addTab(makeSummary('term-gap'));

    let resolveGapReplay!: (value: { data: string; fromSequence: number; throughSequence: number }) => void;
    mocks.GetTerminalReplay
      .mockResolvedValueOnce({ data: btoa('initial'), fromSequence: 1, throughSequence: 2 })
      .mockReturnValueOnce(new Promise((resolve) => { resolveGapReplay = resolve; }));

    const { unmount } = renderGapTerminal(handle, 'term-gap', 'pane-gap');
    await vi.waitFor(() => expect(mocks.writes).toEqual(['initial']));

    // Gap on another backend leaves this mounted terminal untouched.
    resyncTerminalOutputs('other-computer');
    expect(mocks.GetTerminalReplay).toHaveBeenCalledTimes(1);

    // Gap on this backend detaches the live sink, fetches replay, and buffers live chunks.
    mocks.timeline.length = 0;
    resyncTerminalOutputs(HOME_BACKEND);
    await vi.waitFor(() => expect(mocks.GetTerminalReplay).toHaveBeenCalledTimes(2));

    handle.appendOutput('term-gap', encoder.encode('covered-by-replay'), 5);
    handle.appendOutput('term-gap', encoder.encode('-tail'), 6);
    expect(mocks.writes).toEqual(['initial']);

    resolveGapReplay({ data: btoa('full-after-gap'), fromSequence: 1, throughSequence: 5 });
    await vi.waitFor(() => expect(mocks.writes).toEqual(['initial', 'full-after-gap', '-tail']));
    expect(mocks.getLastTerminal()!.resets).toBe(1);
    const resetIdx = mocks.timeline.indexOf('reset');
    const replayIdx = mocks.timeline.indexOf('write:full-after-gap');
    expect(resetIdx).toBeGreaterThan(0);
    expect(mocks.timeline[resetIdx - 1]).toBe('parsed');
    expect(replayIdx).toBeGreaterThan(resetIdx);

    // Live output sink is reattached after gap recovery.
    handle.appendOutput('term-gap', encoder.encode('-live'), 7);
    expect(mocks.writes).toEqual(['initial', 'full-after-gap', '-tail', '-live']);
    unmount();
  });

  it('preserves scrollback on unaffected shells and drops pre-rollover chunks on affected shells', async () => {
    const handle = createThreadTerminalState();
    handle.addTab(makeSummary('term-ok'));
    handle.addTab(makeSummary('term-rollover'));

    // Unaffected shell: receives contiguous chunks 1..3 (and 4 mid-RPC).
    let resolveOkReplay!: (value: { data: string; fromSequence: number; throughSequence: number }) => void;
    mocks.GetTerminalReplay
      .mockResolvedValueOnce({ data: btoa('ok-init'), fromSequence: 1, throughSequence: 2 })
      .mockReturnValueOnce(new Promise((resolve) => { resolveOkReplay = resolve; }));

    const mountedOk = renderGapTerminal(handle, 'term-ok', 'pane-ok');
    await vi.waitFor(() => expect(mocks.writes).toEqual(['ok-init']));
    const okTerm = mocks.getLastTerminal()!;
    handle.appendOutput('term-ok', encoder.encode('-3'), 3);
    expect(mocks.writes).toEqual(['ok-init', '-3']);

    resyncTerminalOutputs(HOME_BACKEND);
    await vi.waitFor(() => expect(mocks.GetTerminalReplay).toHaveBeenCalledTimes(2));
    handle.appendOutput('term-ok', encoder.encode('-4'), 4);
    resolveOkReplay({ data: btoa('256k-tail-only'), fromSequence: 3, throughSequence: 4 });
    await vi.waitFor(() => expect(mocks.writes).toEqual(['ok-init', '-3', '-4']));
    expect(okTerm.resets).toBe(0);
    mountedOk.unmount();

    // Affected shell whose replay rolled over past buffered older chunks (seq 10 and 12):
    // neither old chunk may play after replay (12..50).
    mocks.writes.length = 0;
    let resolveRollover!: (value: { data: string; fromSequence: number; throughSequence: number }) => void;
    mocks.GetTerminalReplay
      .mockResolvedValueOnce({ data: btoa('r-init'), fromSequence: 1, throughSequence: 2 })
      .mockReturnValueOnce(new Promise((resolve) => { resolveRollover = resolve; }));

    const mountedRoll = renderGapTerminal(handle, 'term-rollover', 'pane-roll');
    await vi.waitFor(() => expect(mocks.writes).toEqual(['r-init']));
    const rollTerm = mocks.getLastTerminal()!;

    resyncTerminalOutputs(HOME_BACKEND);
    await vi.waitFor(() => expect(mocks.GetTerminalReplay).toHaveBeenCalledTimes(4));
    handle.appendOutput('term-rollover', encoder.encode('OLD-BEFORE-FROM'), 10);
    handle.appendOutput('term-rollover', encoder.encode('AT-FROM'), 12);
    handle.appendOutput('term-rollover', encoder.encode('AFTER-REPLAY'), 51);
    resolveRollover({ data: btoa('ROLLED-REPLAY'), fromSequence: 12, throughSequence: 50 });
    await vi.waitFor(() => expect(mocks.writes).toEqual(['r-init', 'ROLLED-REPLAY', 'AFTER-REPLAY']));
    expect(rollTerm.resets).toBe(1);
    mountedRoll.unmount();
  });

  it('surfaces a retryable error banner if gap replay fails and recovers on Retry', async () => {
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    const handle = createThreadTerminalState();
    handle.addTab(makeSummary('term-retry'));

    mocks.GetTerminalReplay
      .mockResolvedValueOnce({ data: btoa('init'), fromSequence: 1, throughSequence: 2 })
      .mockRejectedValueOnce(new Error('backend busy'))
      .mockResolvedValueOnce({ data: btoa('recovered'), fromSequence: 1, throughSequence: 5 });

    try {
      const { findByTestId, queryByTestId, unmount } = renderGapTerminal(handle, 'term-retry', 'pane-retry');
      await vi.waitFor(() => expect(mocks.writes).toEqual(['init']));

      resyncTerminalOutputs(HOME_BACKEND);
      expect(await findByTestId('terminal-resync-error')).toBeTruthy();

      // Live chunks arriving while paused in error state stay buffered, not written onto a stale screen.
      handle.appendOutput('term-retry', encoder.encode('-tail'), 6);
      expect(mocks.writes).toEqual(['init']);

      await fireEvent.click(await findByTestId('terminal-resync-retry'));
      await vi.waitFor(() => expect(mocks.writes).toEqual(['init', 'recovered', '-tail']));
      expect(queryByTestId('terminal-resync-error')).toBeNull();
      unmount();
    } finally {
      errSpy.mockRestore();
    }
  });

  it('cold mount drops buffered chunk at fromSequence instead of replaying 1,2,1', async () => {
    const handle = createThreadTerminalState();
    handle.addTab(makeSummary('term-cold-from'));
    let resolveReplay!: (val: { data: string; fromSequence: number; throughSequence: number }) => void;
    mocks.GetTerminalReplay.mockImplementationOnce(() => new Promise((resolve) => {
      resolveReplay = resolve;
    }));

    const { unmount } = renderGapTerminal(handle, 'term-cold-from', 'pane-cold-from');
    await vi.waitFor(() => expect(resolveReplay).toBeDefined());

    handle.appendOutput('term-cold-from', encoder.encode('CHUNK-1'), 1);
    handle.appendOutput('term-cold-from', encoder.encode('CHUNK-3'), 3);
    resolveReplay({ data: btoa('REPLAY-1-2'), fromSequence: 1, throughSequence: 2 });

    await vi.waitFor(() => expect(mocks.writes).toEqual(['REPLAY-1-2', 'CHUNK-3']));
    unmount();
  });

  it('requests a fresh replay when pendingOutput evicts bytes past the replay watermark during resync', async () => {
    const handle = createThreadTerminalState();
    handle.addTab(makeSummary('term-evict'));

    let resolveFirstResync!: (val: { data: string; fromSequence: number; throughSequence: number }) => void;
    mocks.GetTerminalReplay
      .mockResolvedValueOnce({ data: btoa('init'), fromSequence: 1, throughSequence: 2 })
      .mockImplementationOnce(() => new Promise((resolve) => {
        resolveFirstResync = resolve;
      }))
      .mockResolvedValueOnce({ data: btoa('fresh-after-evict'), fromSequence: 5, throughSequence: 10 });

    const { unmount } = renderGapTerminal(handle, 'term-evict', 'pane-evict');
    await vi.waitFor(() => expect(mocks.writes).toEqual(['init']));

    resyncTerminalOutputs(HOME_BACKEND);
    await vi.waitFor(() => expect(resolveFirstResync).toBeDefined());

    const halfCap = Math.floor(PENDING_OUTPUT_LIMITS.bytes / 2) + 1024;
    handle.appendOutput('term-evict', new Uint8Array(halfCap).fill(65), 6);
    handle.appendOutput('term-evict', new Uint8Array(halfCap).fill(66), 7);
    handle.appendOutput('term-evict', encoder.encode('TAIL-8'), 8);

    resolveFirstResync({ data: btoa('stale-through-5'), fromSequence: 1, throughSequence: 5 });

    await vi.waitFor(() => expect(mocks.GetTerminalReplay).toHaveBeenCalledTimes(3));
    await vi.waitFor(() => expect(mocks.writes).toEqual(['init', 'fresh-after-evict']));
    unmount();
  });

  it('unmounting during cold replay does not consume pending output or advance watermarks for a remount', async () => {
    const handle = createThreadTerminalState();
    handle.addTab(makeSummary('term-unmount'));

    let resolveFirst!: (val: { data: string; fromSequence: number; throughSequence: number }) => void;
    mocks.GetTerminalReplay
      .mockImplementationOnce(() => new Promise((resolve) => { resolveFirst = resolve; }))
      .mockResolvedValueOnce({ data: btoa('remount-replay'), fromSequence: 1, throughSequence: 5 });

    const firstMount = renderGapTerminal(handle, 'term-unmount', 'pane-unmount-1');
    await vi.waitFor(() => expect(resolveFirst).toBeDefined());

    firstMount.unmount();
    handle.appendOutput('term-unmount', encoder.encode('TAIL-6'), 6);
    resolveFirst({ data: btoa('stale-replay'), fromSequence: 1, throughSequence: 10 });
    await flushMicrotasks();

    expect(mocks.writes).toEqual([]);
    expect(handle.contiguousBufferedSequence('term-unmount')).toBe(0);

    const secondMount = renderGapTerminal(handle, 'term-unmount', 'pane-unmount-2');
    await vi.waitFor(() => expect(mocks.writes).toEqual(['remount-replay', 'TAIL-6']));
    secondMount.unmount();
  });

  it('releases WebGL2 on warm park and restores WebGL2 when TerminalBody remounts the warm terminal', async () => {
    mocks.webglAddons.length = 0;
    mocks.setProduceWebglCanvas(true);
    try {
      const handle = createThreadTerminalState();
      handle.addTab(makeSummary('term-warm-webgl'));
      mocks.GetTerminalReplay.mockResolvedValueOnce({
        data: btoa('WARM_INITIAL'),
        fromSequence: 1,
        throughSequence: 2,
      });

      const first = renderGapTerminal(handle, 'term-warm-webgl', 'pane-warm-1');
      await vi.waitFor(() => expect(mocks.writes).toEqual(['WARM_INITIAL']));
      const xterm = mocks.getLastTerminal()!;
      expect(mocks.webglAddons).toHaveLength(1);
      expect(mocks.webglAddons[0]!.disposed).toBe(false);

      // Collapse while the tab stays live: xterm parks warm with WebGL released.
      first.unmount();
      expect(xterm.disposed).toBe(false);
      expect(mocks.webglAddons[0]!.disposed).toBe(true);
      expect(mocks.webglAddons[0]!.loseContext).toHaveBeenCalledOnce();

      // Reopen: reuses the warm xterm (no second replay RPC) and calls restoreWebgl().
      const second = renderGapTerminal(handle, 'term-warm-webgl', 'pane-warm-1');
      await tick();
      expect(mocks.GetTerminalReplay).toHaveBeenCalledTimes(1);
      expect(mocks.getLastTerminal()).toBe(xterm);
      expect(mocks.webglAddons).toHaveLength(2);
      expect(mocks.webglAddons[1]!.disposed).toBe(false);
      expect(second.container.querySelector('canvas')).not.toBeNull();

      // Tab exits before unmount: both WebGL and xterm dispose instead of parking.
      handle.removeTab('term-warm-webgl');
      second.unmount();
      expect(mocks.webglAddons[1]!.disposed).toBe(true);
      expect(xterm.disposed).toBe(true);
    } finally {
      mocks.setProduceWebglCanvas(false);
      mocks.webglAddons.length = 0;
    }
  });
});
