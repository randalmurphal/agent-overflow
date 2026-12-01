import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, waitFor } from '@testing-library/svelte';

import TakeControlTerminal from './TakeControlTerminal.svelte';
import { encodeTerminalInput } from '../../types/terminal';
import { isPaneFindOpen, resetPaneFindForTest } from '../../stores/paneFind.svelte';
import { getTerminalFocused } from '../terminal/terminalStore.svelte';
import { setResolvedThemeForTest } from '../../../test/mocks/resolvedThemeMock.svelte';

// xterm can't render under happy-dom, and these tests need to observe the exact
// sequence of write() calls (to prove the replay/live dedup), so swap in a fake
// Terminal that records each write as a decoded string and captures the onData
// handler so we can drive input. Mirrors TerminalBody.test.ts's fake.
const mocks = vi.hoisted(() => {
  const writes: string[] = [];
  const timeline: string[] = [];
  const resizes: Array<[number, number]> = [];
  const decoder = new TextDecoder();
  let lastTerminal: FakeTerminal | null = null;
  const statusListeners = new Set<(backend: string, status: { status: string; nextAttemptAt: number | null }) => void>();
  const track = (terminal: FakeTerminal): void => {
    lastTerminal = terminal;
  };
  class FakeTerminal {
    options: Record<string, unknown> = {};
    dataHandler: ((data: string) => void) | null = null;
    keyEventHandler: ((event: KeyboardEvent) => boolean) | null = null;
    // Records every term.paste(...) so a test can prove the read-only lease
    // gates a right-click paste the same way it gates typed input.
    pastes: string[] = [];
    unicode = { activeVersion: '6' };
    constructor(options: Record<string, unknown> = {}) {
      this.options = { ...options };
      track(this);
    }
    textarea: HTMLTextAreaElement | null = null;
    loadAddon(): void {}
    open(mount?: HTMLElement): void {
      if (!mount) return;
      this.textarea = mount.ownerDocument.createElement('textarea');
      mount.appendChild(this.textarea);
    }
    onWriteParsed(): { dispose(): void } {
      return { dispose: (): void => {} };
    }
    onResize(): { dispose(): void } {
      return { dispose: (): void => {} };
    }
    hasSelection(): boolean {
      return false;
    }
    getSelection(): string {
      return '';
    }
    clearSelection(): void {}
    paste(data: string): void {
      this.pastes.push(data);
      // Real xterm emits pasted text through onData, which is where the
      // component's lease gate lives.
      this.dataHandler?.(data);
    }
    attachCustomKeyEventHandler(handler: (event: KeyboardEvent) => boolean): void {
      this.keyEventHandler = handler;
    }
    // Parsed on a later task, in order, as real xterm does; an empty write
    // only waits for the writes before it.
    write(data: Uint8Array | string, parsed?: () => void): void {
      const text = typeof data === 'string' ? data : decoder.decode(data);
      if (text !== '') {
        writes.push(text);
        timeline.push(`write:${text}`);
      }
      if (parsed) {
        setTimeout(() => {
          searches.push('parsed');
          timeline.push('parsed');
          parsed();
        });
      }
    }
    clear(): void {}
    resets = 0;
    reset(): void {
      this.resets += 1;
      timeline.push('reset');
    }
    // The buffer find scans (terminalFind.svelte.ts): one row of text.
    // Its paint logs on searches (`onRender`).
    bufferText = 'needle needle';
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
      searches.push('paint');
      let live = true;
      return {
        dispose(): void {
          if (!live) return;
          live = false;
          searches.push('unpaint');
        },
      };
    }
    scrollLines(): void {}
    resize(cols: number, rows: number): void {
      resizes.push([cols, rows]);
    }
    onData(cb: (data: string) => void): { dispose(): void } {
      this.dataHandler = cb;
      return { dispose: (): void => {} };
    }
    focus(): void {}
    dispose(): void {}
    get rows(): number {
      return 24;
    }
    get cols(): number {
      return 80;
    }
  }
  // What the parse and the mirror's find did, in order.
  const searches: string[] = [];
  return {
    writes,
    timeline,
    resizes,
    searches,
    statusListeners,
    FakeTerminal,
    getLastTerminal: (): FakeTerminal | null => lastTerminal,
    // Reset between tests so a test waiting on `getLastTerminal()` observes its
    // OWN component's terminal, not a stale one left mounted by a prior test
    // (whose dataHandler is already set, which would let a waitFor pass early).
    resetLastTerminal: (): void => {
      lastTerminal = null;
    },
    ProviderTerminalAttach: vi.fn(),
    ProviderTerminalReplay: vi.fn(),
    ProviderTerminalInput: vi.fn(async () => {}),
    ProviderTerminalResize: vi.fn(async () => {}),
    ProviderTerminalSetControl: vi.fn(async () => {}),
    ProviderTerminalDetach: vi.fn(async () => {}),
    wailsEventOn: vi.fn(),
    addToast: vi.fn(),
    addErrorToast: vi.fn(),
  };
});

vi.mock('@xterm/xterm', () => ({ Terminal: mocks.FakeTerminal }));
vi.mock('@xterm/addon-fit', () => ({ FitAddon: class { fit(): void {} } }));
vi.mock('@xterm/addon-unicode11', () => ({ Unicode11Addon: class {} }));
vi.mock('@xterm/addon-web-links', () => ({ WebLinksAddon: class {} }));
vi.mock('@xterm/addon-webgl', () => ({
  WebglAddon: class {
    onContextLoss(): void {}
    dispose(): void {}
  },
}));
vi.mock('../../stores/keybindings.svelte', () => ({
  eventEscapesTerminalToCommand: vi.fn(() => false),
}));
vi.mock('../../utils/clipboard', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../utils/clipboard')>()),
  copyToClipboard: vi.fn(async () => true),
}));
vi.mock('../../stores/toast.svelte', () => ({ addToast: mocks.addToast, addErrorToast: mocks.addErrorToast }));
// Spread the real module: the bridge already degrades to an empty ITheme
// without a canvas, and a factory that lists only the export this component
// uses turns every LATER export of that module into `undefined` for the whole
// file (frontend/AGENTS.md § Testing). Only the console warning is stubbed.
vi.mock('../terminal/terminalTheme', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../terminal/terminalTheme')>()),
  getXtermTheme: () => ({}),
}));
// A theme a test can flip, to drive the palette effect.
vi.mock('../../stores/themeMode.svelte', async () => ({
  getResolvedTheme: (await import('../../../test/mocks/resolvedThemeMock.svelte')).getResolvedThemeMock,
}));
vi.mock('../../stores/wailsEvents', () => ({ wailsEventOn: mocks.wailsEventOn }));
vi.mock('../../stores/transportStatus.svelte', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../stores/transportStatus.svelte')>()),
  onBackendStatusChange: (listener: (backend: string, status: { status: string; nextAttemptAt: number | null }) => void) => {
    mocks.statusListeners.add(listener);
    return () => {
      mocks.statusListeners.delete(listener);
    };
  },
}));
vi.mock('../../stores/bindings', () => ({
  ProviderTerminalAttach: mocks.ProviderTerminalAttach,
  ProviderTerminalReplay: mocks.ProviderTerminalReplay,
  ProviderTerminalInput: mocks.ProviderTerminalInput,
  ProviderTerminalResize: mocks.ProviderTerminalResize,
  ProviderTerminalSetControl: mocks.ProviderTerminalSetControl,
  ProviderTerminalDetach: mocks.ProviderTerminalDetach,
}));

function b64(text: string): string {
  return btoa(text);
}

let outputHandler: ((payload: unknown) => void) | null = null;
let gapHandler: ((gap: { channel: string; seq: number }, origin: { backendId: string }) => void) | null = null;

function emit(sequence: number, text: string, threadID = 'thread-1', terminalID = 'term-1'): void {
  outputHandler?.({ terminalID, threadID, sequence, data: b64(text) });
}

function emitGap(channel: string, backendId = ''): void {
  gapHandler?.({ channel, seq: 10 }, { backendId });
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

describe('<TakeControlTerminal>', () => {
  let restoreRaf: (() => void) | undefined;

  beforeEach(() => {
    mocks.writes.length = 0;
    mocks.timeline.length = 0;
    mocks.resizes.length = 0;
    mocks.statusListeners.clear();
    outputHandler = null;
    gapHandler = null;
    mocks.resetLastTerminal();
    vi.clearAllMocks();
    mocks.ProviderTerminalInput.mockImplementation(async () => {});
    mocks.ProviderTerminalResize.mockImplementation(async () => {});
    mocks.ProviderTerminalSetControl.mockImplementation(async () => {});
    mocks.ProviderTerminalDetach.mockImplementation(async () => {});
    mocks.wailsEventOn.mockImplementation((name: string, handler: (...args: unknown[]) => void) => {
      if (name === 'provider:terminal_output') outputHandler = handler as (p: unknown) => void;
      if (name === 'transport:gap') {
        gapHandler = handler as (gap: { channel: string; seq: number }, origin: { backendId: string }) => void;
      }
      return () => {};
    });
    mocks.ProviderTerminalAttach.mockResolvedValue({
      terminalID: 'term-1',
      threadID: 'thread-1',
      summary: { cols: 80, rows: 24 },
    });
    // Run rAF synchronously so scheduleFit() resolves without a real frame.
    const frame = vi.spyOn(window, 'requestAnimationFrame')
      .mockImplementation((cb: FrameRequestCallback) => {
        cb(0);
        return 0;
      });
    restoreRaf = () => frame.mockRestore();
  });

  afterEach(() => {
    cleanup();
    restoreRaf?.();
    restoreRaf = undefined;
  });

  it('dedupes the replay/live overlap by the watermark and drains only newer chunks', async () => {
    // The backend ring keeps buffering across attach, so chunks emitted in the
    // attach→replay window appear in BOTH the live stream and the replay
    // snapshot. The component must write the replay frame once and drain only
    // the buffered chunks above the watermark — never double-render the overlap.
    const replay = deferred<{ data: string; fromSequence: number; throughSequence: number }>();
    mocks.ProviderTerminalReplay.mockReturnValue(replay.promise);

    render(TakeControlTerminal, { props: { paneId: 'tc-1', threadId: 'thread-1' } });

    // Wait until hydrate() has built the terminal and is awaiting the replay.
    await waitFor(() => {
      expect(mocks.getLastTerminal()).not.toBeNull();
      expect(mocks.ProviderTerminalReplay).toHaveBeenCalled();
    });

    // Emit live chunks BEFORE the replay resolves — these buffer. seq 1 & 2 are
    // also covered by the replay watermark (2); seq 3 is genuinely newer.
    emit(1, 'a');
    emit(2, 'b');
    emit(3, 'c');
    // A chunk for a different thread must be ignored entirely.
    emit(99, 'OTHER', 'thread-2');

    replay.resolve({ data: b64('REPLAY'), fromSequence: 1, throughSequence: 2 });

    await waitFor(() => expect(mocks.writes).toContain('c'));
    // Post-hydrate live chunk writes straight through.
    emit(4, 'd');
    await waitFor(() => expect(mocks.writes).toContain('d'));

    // Replay frame, then only the above-watermark buffered chunk, then the live
    // one. No 'a'/'b' (deduped), no duplicates, no cross-thread 'OTHER'.
    expect(mocks.writes).toEqual(['REPLAY', 'c', 'd']);
  });

  it('sizes the grid to the backend summary before writing the replay frame', async () => {
    mocks.ProviderTerminalReplay.mockResolvedValue({
      data: b64('FRAME'),
      fromSequence: 0,
      throughSequence: 0,
    });

    render(TakeControlTerminal, { props: { paneId: 'tc-1', threadId: 'thread-1' } });

    await waitFor(() => expect(mocks.writes).toContain('FRAME'));
    // The pre-replay resize uses the summary's (cols, rows).
    expect(mocks.resizes[0]).toEqual([80, 24]);
  });

  it('gates input on the take-control lease', async () => {
    mocks.ProviderTerminalReplay.mockResolvedValue({
      data: '',
      fromSequence: 0,
      throughSequence: 0,
    });

    const { getByRole } = render(TakeControlTerminal, {
      props: { paneId: 'tc-1', threadId: 'thread-1' },
    });

    await waitFor(() => expect(mocks.getLastTerminal()?.dataHandler).toBeTruthy());
    const term = mocks.getLastTerminal()!;

    // Read-only by default: a keystroke is swallowed, never sent to the PTY.
    term.dataHandler!('x');
    expect(mocks.ProviderTerminalInput).not.toHaveBeenCalled();

    // Acquire control, then the same keystroke is delivered.
    await fireEvent.click(getByRole('button', { name: 'Take control' }));
    await waitFor(() =>
      expect(mocks.ProviderTerminalSetControl).toHaveBeenCalledWith('thread-1', true),
    );
    await waitFor(() => expect(getByRole('button', { name: 'Release control' })).toBeTruthy());

    term.dataHandler!('y');
    expect(mocks.ProviderTerminalInput).toHaveBeenCalledWith(
      'thread-1',
      encodeTerminalInput('y'),
    );
  });

  it('gates a right-click paste on the same lease as typed input', async () => {
    mocks.ProviderTerminalReplay.mockResolvedValue({
      data: '',
      fromSequence: 0,
      throughSequence: 0,
    });
    const readText = vi.fn(async () => 'pasted');
    Object.defineProperty(globalThis.navigator, 'clipboard', {
      value: { readText },
      configurable: true,
      writable: true,
    });

    const { getByRole, container } = render(TakeControlTerminal, {
      props: { paneId: 'tc-rc', threadId: 'thread-1' },
    });
    await waitFor(() => expect(mocks.getLastTerminal()?.dataHandler).toBeTruthy());
    const term = mocks.getLastTerminal()!;
    const mount = container.querySelector<HTMLElement>('[data-testid="take-control-mount"]');
    expect(mount).toBeTruthy();

    // Read-only: the paste lands in xterm (so the user sees the same thing a
    // keystroke does — nothing) but never reaches the PTY.
    mount!.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true }));
    await waitFor(() => expect(term.pastes).toEqual(['pasted']));
    expect(mocks.ProviderTerminalInput).not.toHaveBeenCalled();

    await fireEvent.click(getByRole('button', { name: 'Take control' }));
    await waitFor(() => expect(getByRole('button', { name: 'Release control' })).toBeTruthy());

    mount!.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true }));
    await waitFor(() =>
      expect(mocks.ProviderTerminalInput).toHaveBeenCalledWith(
        'thread-1',
        encodeTerminalInput('pasted'),
      ),
    );
  });

  it('waits for the in-flight input write before sending later keystrokes', async () => {
    mocks.ProviderTerminalReplay.mockResolvedValue({
      data: '',
      fromSequence: 0,
      throughSequence: 0,
    });
    const firstWrite = deferred<void>();
    mocks.ProviderTerminalInput
      .mockReturnValueOnce(firstWrite.promise)
      .mockResolvedValue(undefined);

    const { getByRole } = render(TakeControlTerminal, {
      props: { paneId: 'tc-1', threadId: 'thread-1' },
    });
    await waitFor(() => expect(mocks.getLastTerminal()?.dataHandler).toBeTruthy());
    await fireEvent.click(getByRole('button', { name: 'Take control' }));
    await waitFor(() => expect(getByRole('button', { name: 'Release control' })).toBeTruthy());

    const handler = mocks.getLastTerminal()!.dataHandler!;
    handler('a');
    handler('b');

    expect(mocks.ProviderTerminalInput).toHaveBeenCalledTimes(1);
    expect(mocks.ProviderTerminalInput).toHaveBeenCalledWith(
      'thread-1',
      encodeTerminalInput('a'),
    );

    firstWrite.resolve();
    await firstWrite.promise;
    await Promise.resolve();

    expect(mocks.ProviderTerminalInput).toHaveBeenCalledTimes(2);
    expect(mocks.ProviderTerminalInput).toHaveBeenLastCalledWith(
      'thread-1',
      encodeTerminalInput('b'),
    );
  });

  it('releases the lease and re-gates input when control is dropped', async () => {
    mocks.ProviderTerminalReplay.mockResolvedValue({
      data: '',
      fromSequence: 0,
      throughSequence: 0,
    });

    const { getByRole } = render(TakeControlTerminal, {
      props: { paneId: 'tc-1', threadId: 'thread-1' },
    });

    await waitFor(() => expect(mocks.getLastTerminal()?.dataHandler).toBeTruthy());
    const term = mocks.getLastTerminal()!;

    // Acquire, then release control.
    await fireEvent.click(getByRole('button', { name: 'Take control' }));
    await waitFor(() => expect(getByRole('button', { name: 'Release control' })).toBeTruthy());
    await fireEvent.click(getByRole('button', { name: 'Release control' }));
    await waitFor(() =>
      expect(mocks.ProviderTerminalSetControl).toHaveBeenLastCalledWith('thread-1', false),
    );
    await waitFor(() => expect(getByRole('button', { name: 'Take control' })).toBeTruthy());

    // Back to read-only: a keystroke is swallowed again, never sent to the PTY.
    mocks.ProviderTerminalInput.mockClear();
    term.dataHandler!('z');
    expect(mocks.ProviderTerminalInput).not.toHaveBeenCalled();
  });

  it('drains accepted input before releasing control and drops input typed during release', async () => {
    mocks.ProviderTerminalReplay.mockResolvedValue({
      data: '',
      fromSequence: 0,
      throughSequence: 0,
    });
    const activeWrite = deferred<void>();
    mocks.ProviderTerminalInput.mockReturnValueOnce(activeWrite.promise);

    const { getByRole } = render(TakeControlTerminal, {
      props: { paneId: 'tc-1', threadId: 'thread-1' },
    });
    await waitFor(() => expect(mocks.getLastTerminal()?.dataHandler).toBeTruthy());
    await fireEvent.click(getByRole('button', { name: 'Take control' }));
    await waitFor(() => expect(getByRole('button', { name: 'Release control' })).toBeTruthy());

    const handler = mocks.getLastTerminal()!.dataHandler!;
    handler('a');
    handler('b');
    const releaseClick = fireEvent.click(getByRole('button', { name: 'Release control' }));

    await waitFor(() => expect(getByRole('button', { name: 'Take control' })).toBeDisabled());
    handler('c');
    expect(mocks.ProviderTerminalSetControl).not.toHaveBeenLastCalledWith('thread-1', false);
    expect(mocks.ProviderTerminalInput).toHaveBeenCalledTimes(1);

    // A second click during the transition cannot start a competing acquire.
    await fireEvent.click(getByRole('button', { name: 'Take control' }));
    expect(mocks.ProviderTerminalSetControl).toHaveBeenCalledTimes(1);

    activeWrite.resolve();
    await activeWrite.promise;
    await releaseClick;
    await waitFor(() =>
      expect(mocks.ProviderTerminalSetControl).toHaveBeenLastCalledWith('thread-1', false),
    );
    expect(mocks.ProviderTerminalInput).toHaveBeenCalledTimes(2);
    expect(mocks.ProviderTerminalInput).toHaveBeenLastCalledWith(
      'thread-1',
      encodeTerminalInput('b'),
    );
  });

  it('surfaces a toggle failure and leaves the lease unchanged', async () => {
    mocks.ProviderTerminalReplay.mockResolvedValue({
      data: '',
      fromSequence: 0,
      throughSequence: 0,
    });
    const failure = new Error('lease busy');
    mocks.ProviderTerminalSetControl.mockRejectedValue(failure);

    const { getByRole } = render(TakeControlTerminal, {
      props: { paneId: 'tc-1', threadId: 'thread-1' },
    });

    await waitFor(() => expect(mocks.getLastTerminal()?.dataHandler).toBeTruthy());
    const term = mocks.getLastTerminal()!;

    await fireEvent.click(getByRole('button', { name: 'Take control' }));
    await waitFor(() =>
      expect(mocks.addErrorToast).toHaveBeenCalledWith(
        expect.stringContaining('Take control failed'),
        failure,
      ),
    );

    // The lease never latched: still read-only, and input stays swallowed.
    expect(getByRole('button', { name: 'Take control' })).toBeTruthy();
    term.dataHandler!('y');
    expect(mocks.ProviderTerminalInput).not.toHaveBeenCalled();
  });

  it('compensates when an acquire completes after the pane is destroyed', async () => {
    mocks.ProviderTerminalReplay.mockResolvedValue({
      data: '',
      fromSequence: 0,
      throughSequence: 0,
    });
    const acquire = deferred<void>();
    mocks.ProviderTerminalSetControl
      .mockReturnValueOnce(acquire.promise)
      .mockResolvedValue(undefined);

    const { getByRole, unmount } = render(TakeControlTerminal, {
      props: { paneId: 'tc-1', threadId: 'thread-1' },
    });
    await waitFor(() => expect(mocks.getLastTerminal()?.dataHandler).toBeTruthy());
    const acquireClick = fireEvent.click(getByRole('button', { name: 'Take control' }));
    await waitFor(() =>
      expect(mocks.ProviderTerminalSetControl).toHaveBeenCalledWith('thread-1', true),
    );

    unmount();
    expect(mocks.ProviderTerminalDetach).toHaveBeenCalledWith('thread-1');
    acquire.resolve();
    await acquireClick;

    await waitFor(() =>
      expect(mocks.ProviderTerminalSetControl).toHaveBeenLastCalledWith('thread-1', false),
    );
  });

  it('surfaces an attach failure instead of mounting a terminal', async () => {
    mocks.ProviderTerminalAttach.mockRejectedValue(new Error('no live session'));

    const { findByText, queryByTestId } = render(TakeControlTerminal, {
      props: { paneId: 'tc-1', threadId: 'thread-1' },
    });

    expect(await findByText(/Could not attach/i)).toBeTruthy();
    expect(mocks.ProviderTerminalReplay).not.toHaveBeenCalled();
    expect(queryByTestId('take-control-find')).toBeNull();
  });

  it('finds in the mirror from its button, under this pane, and a close returns focus to the mirror', async () => {
    resetPaneFindForTest();
    mocks.searches.length = 0;
    mocks.ProviderTerminalReplay.mockResolvedValue({ data: b64('FRAME'), fromSequence: 0, throughSequence: 0 });

    const { findByTestId, getByTestId, queryByTestId, unmount } = render(TakeControlTerminal, {
      props: { paneId: 'tc-find', threadId: 'thread-1' },
    });
    expect(queryByTestId('take-control-find')).toBeNull();
    const button = await findByTestId('take-control-find');
    // The find (and its button) arrive once the replay frame is parsed.
    expect(mocks.searches).toEqual(['parsed']);
    expect(button.getAttribute('title')).toBe('Find in Terminal');
    await fireEvent.click(button);

    const input = (await findByTestId('pane-find-input')) as HTMLInputElement;
    await waitFor(() => expect(document.activeElement).toBe(input));
    // The bar floats over the mirror, beside its mount in the same host, so
    // the grid and the PTY keep their size (geometry:
    // TerminalSurface.find.browser.test.ts, same overlay class).
    const overlay = getByTestId('pane-find-bar').closest('[data-terminal-find-overlay]')!;
    expect(overlay.classList.contains('absolute')).toBe(true);
    expect(overlay.previousElementSibling).toBe(getByTestId('take-control-mount'));
    // Focus in the bar is focus in the mirror, as in the xterm.
    expect(getTerminalFocused('tc-find')).toBe(true);
    mocks.getLastTerminal()!.textarea!.focus();
    expect(getTerminalFocused('tc-find')).toBe(true);
    input.focus();
    expect(input.placeholder).toBe('Find in terminal');
    await fireEvent.input(input, { target: { value: 'needle' } });
    expect(mocks.searches).toEqual(['parsed', 'paint']);
    await waitFor(() => expect(getByTestId('pane-find-count').textContent?.trim()).toBe('2/2'));
    await fireEvent.keyDown(input, { key: 'Enter' });
    await waitFor(() => expect(getByTestId('pane-find-count').textContent?.trim()).toBe('1/2'));

    await fireEvent.click(getByTestId('pane-find-close'));
    expect(queryByTestId('pane-find-bar')).toBeNull();
    expect(mocks.searches.slice(-1)).toEqual(['unpaint']);
    await waitFor(() => expect(document.activeElement).toBe(mocks.getLastTerminal()!.textarea));
    expect(isPaneFindOpen('tc-find')).toBe(false);

    // A theme change repaints the open query's matches.
    await fireEvent.click(getByTestId('take-control-find'));
    mocks.searches.length = 0;
    try {
      setResolvedThemeForTest('light');
      const repaint = ['unpaint', 'paint'];
      await waitFor(() => expect(mocks.searches).toEqual(repaint));
      setResolvedThemeForTest('dark');
      await waitFor(() => expect(mocks.searches).toEqual([...repaint, ...repaint]));
    } finally {
      setResolvedThemeForTest('dark');
    }
    mocks.searches.length = 0;
    unmount();
    // The unmount clears its matches.
    expect(mocks.searches).toEqual(['unpaint']);
    resetPaneFindForTest();
  });

  it('replays and resets the terminal on a provider:terminal_output transport gap', async () => {
    mocks.ProviderTerminalReplay.mockResolvedValueOnce({
      data: b64('initial'),
      fromSequence: 1,
      throughSequence: 2,
    });
    const gapReplay = deferred<{ data: string; fromSequence: number; throughSequence: number }>();
    mocks.ProviderTerminalReplay.mockReturnValueOnce(gapReplay.promise);

    render(TakeControlTerminal, { props: { paneId: 'tc-gap', threadId: 'thread-1' } });
    await waitFor(() => expect(mocks.writes).toEqual(['initial']));

    // Unrelated gap channel does nothing.
    emitGap('terminal:output');
    expect(mocks.ProviderTerminalReplay).toHaveBeenCalledTimes(1);

    // Gap on provider:terminal_output re-fetches replay, buffering live chunks until it settles.
    emitGap('provider:terminal_output');
    await waitFor(() => expect(mocks.ProviderTerminalReplay).toHaveBeenCalledTimes(2));

    emit(5, 'covered-by-replay');
    emit(6, '-tail');
    expect(mocks.writes).toEqual(['initial']);

    gapReplay.resolve({ data: b64('full-after-gap'), fromSequence: 1, throughSequence: 5 });
    await waitFor(() => expect(mocks.writes).toEqual(['initial', 'full-after-gap', '-tail']));
    expect(mocks.getLastTerminal()!.resets).toBe(1);
    // Reset must run strictly AFTER xterm's async parser flushes prior writes,
    // never synchronously ahead of them.
    const resetIdx = mocks.timeline.indexOf('reset');
    const replayIdx = mocks.timeline.indexOf('write:full-after-gap');
    expect(resetIdx).toBeGreaterThan(0);
    expect(mocks.timeline[resetIdx - 1]).toBe('parsed');
    expect(replayIdx).toBeGreaterThan(resetIdx);
  });

  it('drops take-control lease on disconnect and reattaches read-only with replay on reconnect', async () => {
    mocks.ProviderTerminalReplay
      .mockResolvedValueOnce({ data: b64('initial'), fromSequence: 1, throughSequence: 2 })
      .mockResolvedValueOnce({ data: b64('reconnected-frame'), fromSequence: 1, throughSequence: 4 });

    const { getByRole } = render(TakeControlTerminal, { props: { paneId: 'tc-reconnect', threadId: 'thread-1' } });
    await waitFor(() => expect(mocks.writes).toEqual(['initial']));

    const button = getByRole('button', { name: 'Take control' });
    await fireEvent.click(button);
    await waitFor(() => expect(getByRole('button', { name: 'Release control' })).toBeTruthy());

    // Socket drops: server released both attachment and control lease.
    for (const listener of mocks.statusListeners) {
      listener('', { status: 'reconnecting', nextAttemptAt: null });
    }
    await waitFor(() => expect(getByRole('button', { name: 'Take control' })).toBeTruthy());

    // Reconnect: reattaches read-only, replays missed output in stream order, does not re-acquire control.
    mocks.timeline.length = 0;
    for (const listener of mocks.statusListeners) {
      listener('', { status: 'connected', nextAttemptAt: null });
    }
    await waitFor(() => expect(mocks.ProviderTerminalAttach).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(mocks.writes).toEqual(['initial', 'reconnected-frame']));
    expect(getByRole('button', { name: 'Take control' })).toBeTruthy();
    expect(mocks.ProviderTerminalSetControl).toHaveBeenCalledTimes(1);
    const resetIdx = mocks.timeline.indexOf('reset');
    expect(resetIdx).toBeGreaterThan(0);
    expect(mocks.timeline[resetIdx - 1]).toBe('parsed');
  });

  it('surfaces an attach error visibly if reattach fails after reconnect', async () => {
    mocks.ProviderTerminalReplay.mockResolvedValueOnce({
      data: b64('initial'),
      fromSequence: 1,
      throughSequence: 2,
    });
    const { findByText } = render(TakeControlTerminal, { props: { paneId: 'tc-reattach-fail', threadId: 'thread-1' } });
    await waitFor(() => expect(mocks.writes).toEqual(['initial']));

    mocks.ProviderTerminalAttach.mockRejectedValueOnce(new Error('session ended'));
    for (const listener of mocks.statusListeners) {
      listener('', { status: 'reconnecting', nextAttemptAt: null });
    }
    for (const listener of mocks.statusListeners) {
      listener('', { status: 'connected', nextAttemptAt: null });
    }
    expect(await findByText(/Could not attach.*session ended/i)).toBeTruthy();
  });

  it('ignores old-PTY chunks and recovers cleanly on a replacement PTY and failed replay retry', async () => {
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    mocks.ProviderTerminalAttach
      .mockResolvedValueOnce({ terminalID: 'term-old', summary: { cols: 80, rows: 24 } })
      .mockResolvedValueOnce({ terminalID: 'term-new', summary: { cols: 80, rows: 24 } });
    mocks.ProviderTerminalReplay
      .mockResolvedValueOnce({ data: b64('old-screen'), fromSequence: 1, throughSequence: 50 })
      .mockRejectedValueOnce(new Error('replay timeout'))
      .mockResolvedValueOnce({ data: b64('new-screen'), fromSequence: 1, throughSequence: 1 });

    try {
      const { findByTestId, queryByTestId } = render(TakeControlTerminal, {
        props: { paneId: 'tc-replace', threadId: 'thread-1' },
      });
      await waitFor(() => expect(mocks.writes).toEqual(['old-screen']));

      for (const listener of mocks.statusListeners) {
        listener('', { status: 'reconnecting', nextAttemptAt: null });
      }
      for (const listener of mocks.statusListeners) {
        listener('', { status: 'connected', nextAttemptAt: null });
      }

      // Replay failed after reattach to term-new: visible error banner, no stale resume.
      expect(await findByTestId('take-control-replay-error')).toBeTruthy();

      // An old-PTY chunk with a high sequence AND a new-PTY chunk with seq 2 arrive while paused.
      emit(99, 'STALE-OLD-PTY', 'thread-1', 'term-old');
      emit(2, '-new-tail', 'thread-1', 'term-new');
      expect(mocks.writes).toEqual(['old-screen']);

      // Retry succeeds: drops old-PTY chunk, writes replacement PTY replay + seq 2 tail.
      await fireEvent.click(await findByTestId('take-control-replay-retry'));
      await waitFor(() => expect(mocks.writes).toEqual(['old-screen', 'new-screen', '-new-tail']));
      expect(queryByTestId('take-control-replay-error')).toBeNull();

      // Post-recovery live chunk from old PTY stays ignored; live chunk from new PTY renders.
      emit(100, 'LATE-OLD', 'thread-1', 'term-old');
      emit(3, '-live', 'thread-1', 'term-new');
      expect(mocks.writes).toEqual(['old-screen', 'new-screen', '-new-tail', '-live']);
    } finally {
      errSpy.mockRestore();
    }
  });

  it('blocks keystrokes while failed replay freezes display and retries when pending output evicts past watermark', async () => {
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    let resolveEvictedReplay!: (val: { data: string; fromSequence: number; throughSequence: number }) => void;
    mocks.ProviderTerminalReplay
      .mockResolvedValueOnce({ data: b64('initial'), fromSequence: 1, throughSequence: 2 })
      .mockRejectedValueOnce(new Error('replay failed'))
      .mockImplementationOnce(() => new Promise((resolve) => {
        resolveEvictedReplay = resolve;
      }))
      .mockResolvedValueOnce({ data: b64('fresh-after-evict'), fromSequence: 5, throughSequence: 10 });

    try {
      const { getByRole, findByTestId, queryByTestId } = render(TakeControlTerminal, {
        props: { paneId: 'tc-frozen-evict', threadId: 'thread-1' },
      });
      await waitFor(() => expect(mocks.writes).toEqual(['initial']));

      // Acquire control so typing normally forwards to ProviderTerminalInput.
      await fireEvent.click(getByRole('button', { name: 'Take control' }));
      await waitFor(() => expect(getByRole('button', { name: 'Release control' })).toBeTruthy());
      const term = mocks.getLastTerminal()!;

      // Gap replay fails while control is still held: typing must NOT forward blindly.
      emitGap('provider:terminal_output');
      expect(await findByTestId('take-control-replay-error')).toBeTruthy();
      mocks.ProviderTerminalInput.mockClear();
      term.dataHandler!('blind-keystroke');
      expect(mocks.ProviderTerminalInput).not.toHaveBeenCalled();

      // Click Retry; while replay (throughSequence=5) is in flight, flood >1 MB
      // so chunk 6 (> 5) is evicted from pendingOutput.
      await fireEvent.click(await findByTestId('take-control-replay-retry'));
      await waitFor(() => expect(resolveEvictedReplay).toBeDefined());
      const bigPayload = 'A'.repeat(600_000);
      emit(6, bigPayload, 'thread-1', 'term-1');
      emit(7, bigPayload, 'thread-1', 'term-1');
      emit(8, 'TAIL-8', 'thread-1', 'term-1');

      resolveEvictedReplay({ data: b64('stale-through-5'), fromSequence: 1, throughSequence: 5 });

      // Must discard discontinuous tail and pull the 4th replay cleanly.
      await waitFor(() => expect(mocks.ProviderTerminalReplay).toHaveBeenCalledTimes(4));
      await waitFor(() => expect(mocks.writes).toEqual(['initial', 'fresh-after-evict']));
      expect(queryByTestId('take-control-replay-error')).toBeNull();

      // Once recovered, typing resumes forwarding.
      term.dataHandler!('ok');
      expect(mocks.ProviderTerminalInput).toHaveBeenCalledWith('thread-1', encodeTerminalInput('ok'));
    } finally {
      errSpy.mockRestore();
    }
  });

  it('surfaces retry state and blocks blind input when initial cold-mount replay fails', async () => {
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    mocks.ProviderTerminalReplay
      .mockRejectedValueOnce(new Error('initial replay unavailable'))
      .mockResolvedValueOnce({ data: b64('cold-recovered'), fromSequence: 1, throughSequence: 3 });

    try {
      const { getByRole, findByTestId, queryByTestId } = render(TakeControlTerminal, {
        props: { paneId: 'tc-cold-fail', threadId: 'thread-1' },
      });

      expect(await findByTestId('take-control-replay-error')).toBeTruthy();

      // Even if user acquires control, typing stays blocked while initial replay is failed.
      await fireEvent.click(getByRole('button', { name: 'Take control' }));
      await waitFor(() => expect(getByRole('button', { name: 'Release control' })).toBeTruthy());
      const term = mocks.getLastTerminal()!;
      mocks.ProviderTerminalInput.mockClear();
      term.dataHandler!('blind');
      expect(mocks.ProviderTerminalInput).not.toHaveBeenCalled();

      // Retry recovers replay and unlocks typing.
      await fireEvent.click(await findByTestId('take-control-replay-retry'));
      await waitFor(() => expect(mocks.writes).toEqual(['cold-recovered']));
      expect(queryByTestId('take-control-replay-error')).toBeNull();
      term.dataHandler!('live');
      expect(mocks.ProviderTerminalInput).toHaveBeenCalledWith('thread-1', encodeTerminalInput('live'));
    } finally {
      errSpy.mockRestore();
    }
  });
});
