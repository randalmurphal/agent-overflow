import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  clearUiRenderTrace,
  flushUiRenderTrace,
  getUiRenderTraceRecords,
  installUiRenderTraceApi,
  isUiRenderTraceEnabled,
  recordUiTrace,
  scheduleDomUiTrace,
  setUiRenderTraceEnabled,
  setBugReportStickState,
  setUiTraceFile,
  snapshotChatDomForTrace,
} from './uiRenderTrace';
import {
  getPaneGeometryRecording,
  installPaneGeometryProbe,
  setPaneGeometryRecording,
  stopPaneGeometryRecording,
  type PaneGeometrySnapshot,
} from './paneGeometryProbe';
import { createStickStateDevHook } from './scroll/devHook';
import { uiTraceFile } from '../stores/uiTraceFile';
import { getBindingMock, setBindingMock } from '../../test/mocks/bindings-app';
import { pairViewOnly, resetToLocalPage } from '../../test/helpers/scopes';
import { __resetScopesForTest, setPageGrantsFromBootstrap } from '../transport/scopes';

describe('uiRenderTrace', () => {
  beforeEach(() => {
    resetToLocalPage();
    setUiTraceFile(uiTraceFile);
  });
  afterEach(() => {
    clearUiRenderTrace();
    setUiRenderTraceEnabled(false);
    delete window.__agentOverflowUiTrace;
    stopPaneGeometryRecording();
    delete (navigator as { clipboard?: unknown }).clipboard;
    window.history.replaceState(null, '', '/');
    vi.restoreAllMocks();
    vi.useRealTimers();
    resetToLocalPage();
  });

  it('does not record while disabled', () => {
    setUiRenderTraceEnabled(false);

    recordUiTrace('chat.state', { threadId: 't1' });

    expect(getUiRenderTraceRecords()).toEqual([]);
  });

  it.each([false, true])('waits for bootstrap before deciding whether to write a trace (remote=%s)', async (remote) => {
    __resetScopesForTest();
    const append = setBindingMock('AppendUIRenderTraceBatch', async () => '/tmp/ui-render.jsonl');
    setUiRenderTraceEnabled(true);
    recordUiTrace('before.bootstrap', {});
    const flush = flushUiRenderTrace();
    await Promise.resolve();
    expect(append).not.toHaveBeenCalled();
    setPageGrantsFromBootstrap(remote);
    await expect(flush).resolves.toBe(remote ? null : '/tmp/ui-render.jsonl');
    expect(append).toHaveBeenCalledTimes(remote ? 0 : 1);
    expect(getUiRenderTraceRecords()).toContainEqual(expect.objectContaining({ label: 'before.bootstrap' }));
  });

  it('records bounded snapshots when enabled', () => {
    setUiRenderTraceEnabled(true);

    recordUiTrace('chat.state', { threadId: 't1' });

    const records = getUiRenderTraceRecords();
    expect(records).toHaveLength(1);
    expect(records[0]?.label).toBe('chat.state');
    expect(records[0]?.data).toEqual({ threadId: 't1' });
    expect(records[0]?.seq).toBeGreaterThan(0);
  });

  it('coalesces repeated DOM traces and throttles the next snapshot', async () => {
    vi.useFakeTimers();
    vi.setSystemTime(0);
    const frameCallbacks: FrameRequestCallback[] = [];
    vi.spyOn(globalThis, 'requestAnimationFrame').mockImplementation((callback) => {
      frameCallbacks.push(callback);
      return frameCallbacks.length;
    });
    vi.spyOn(globalThis, 'cancelAnimationFrame').mockImplementation(() => {});
    setUiRenderTraceEnabled(true);

    scheduleDomUiTrace('chat', 'chat.dom', () => ({ version: 'old' }));
    scheduleDomUiTrace('chat', 'chat.dom', () => ({ version: 'latest' }));

    expect(getUiRenderTraceRecords()).toEqual([]);
    expect(frameCallbacks).toHaveLength(1);
    frameCallbacks.shift()?.(0);

    expect(getUiRenderTraceRecords()).toMatchObject([
      { label: 'chat.dom', data: { version: 'latest' } },
    ]);

    scheduleDomUiTrace('chat', 'chat.dom', () => ({ version: 'delayed' }));
    expect(frameCallbacks).toHaveLength(0);
    await vi.advanceTimersByTimeAsync(249);
    expect(frameCallbacks).toHaveLength(0);

    await vi.advanceTimersByTimeAsync(1);
    expect(frameCallbacks).toHaveLength(1);
    frameCallbacks.shift()?.(250);

    expect(getUiRenderTraceRecords()).toMatchObject([
      { label: 'chat.dom', data: { version: 'latest' } },
      { label: 'chat.dom', data: { version: 'delayed' } },
    ]);
  });

  it('snapshots chat DOM row identity without reading row text previews', () => {
    const root = document.createElement('div');
    root.dataset.threadId = 'thread-1';
    root.innerHTML = `
      <div data-item-id="item-1">large rendered row text</div>
      <div data-item-id="item-2">another rendered row</div>
      <div data-testid="message-timeline-scroll"></div>
    `;

    const snapshot = snapshotChatDomForTrace(root);

    expect(snapshot.timelineRows).toEqual([
      { itemId: 'item-1' },
      { itemId: 'item-2' },
    ]);
  });

  it('flushes trace records to the backend in compact batches', async () => {
    setBindingMock('AppendUIRenderTraceBatch', async () => '/tmp/ui-render.jsonl');
    setUiRenderTraceEnabled(true);

    recordUiTrace('chat.state', { threadId: 't1' });

    const path = await flushUiRenderTrace();
    const appendTrace = getBindingMock('AppendUIRenderTraceBatch');
    const lines = appendTrace?.mock.calls[0]?.[0] as string[] | undefined;
    expect(path).toBe('/tmp/ui-render.jsonl');
    expect(lines).toHaveLength(1);
    expect(JSON.parse(lines?.[0] ?? '{}')).toMatchObject({
      label: 'chat.state',
      data: { threadId: 't1' },
    });
  });

  it('keeps remote browser traces in memory without host writes or bookmarks', async () => {
    const append = setBindingMock('AppendUIRenderTraceBatch', async () => '/tmp/ui-render.jsonl');
    const bookmark = setBindingMock('BookmarkUIRenderTrace', async () => '/tmp/bookmark.jsonl');
    await pairViewOnly();
    installUiRenderTraceApi(uiTraceFile);
    setUiRenderTraceEnabled(true);
    recordUiTrace('chat.state', { threadId: 'remote-thread' });
    await expect(flushUiRenderTrace()).resolves.toBeNull();
    window.dispatchEvent(new KeyboardEvent('keydown', { ctrlKey: true, shiftKey: true, code: 'KeyB' }));
    await vi.waitFor(() => expect(getUiRenderTraceRecords().some((row) => row.label === 'user.bugReport')).toBe(true));
    await flushUiRenderTrace();
    expect(getUiRenderTraceRecords()).toContainEqual(expect.objectContaining({ label: 'chat.state' }));
    expect(append).not.toHaveBeenCalled();
    expect(bookmark).not.toHaveBeenCalled();
  });

  it('a bug report carries the installed timeline stick state, and none once it uninstalls', async () => {
    await pairViewOnly();
    installUiRenderTraceApi(uiTraceFile);
    setUiRenderTraceEnabled(true);
    const hook = createStickStateDevHook({
      flags: () => ({ isAtBottomState: true, escapedFromLockState: false, isNearBottomState: true, pauseDepth: 7, warm: true }),
      spring: { stopRequested: () => false, token: () => 1, refusalLatched: () => false },
      intent: { debugState: () => ({}) as never },
      scrollEl: () => undefined,
      targetScrollTop: () => 0,
    });
    const capture = async (): Promise<unknown> => {
      clearUiRenderTrace();
      window.dispatchEvent(new KeyboardEvent('keydown', { ctrlKey: true, shiftKey: true, code: 'KeyB' }));
      let marker: { data: unknown } | undefined;
      await vi.waitFor(() => {
        marker = getUiRenderTraceRecords().find((row) => row.label === 'user.bugReport');
        expect(marker).toBeDefined();
      });
      return (marker!.data as { stickState: unknown }).stickState;
    };

    hook.install();
    expect(await capture()).toMatchObject({ pauseDepth: 7 });
    hook.uninstall();
    expect(await capture()).toBeNull();
  });

  it('discards queued file writes and stale file paths when host access disappears', async () => {
    const append = setBindingMock('AppendUIRenderTraceBatch', async () => '/tmp/ui-render.jsonl');
    setUiRenderTraceEnabled(true);
    recordUiTrace('chat.state', {});
    await expect(flushUiRenderTrace()).resolves.toBe('/tmp/ui-render.jsonl');
    recordUiTrace('chat.pending', {});
    await pairViewOnly();
    await expect(flushUiRenderTrace()).resolves.toBeNull();
    resetToLocalPage();
    await expect(flushUiRenderTrace()).resolves.toBeNull();
    expect(append).toHaveBeenCalledTimes(1);
  });

  it('installs the dev console API', async () => {
    setBindingMock('AppendUIRenderTraceBatch', async () => '/tmp/ui-render.jsonl');
    installUiRenderTraceApi(uiTraceFile);

    window.__agentOverflowUiTrace?.enable();
    recordUiTrace('timeline.state', { itemCount: 2 });

    expect(isUiRenderTraceEnabled()).toBe(true);
    expect(window.__agentOverflowUiTrace?.recent(1)[0]?.label).toBe('timeline.state');
    expect(window.__agentOverflowUiTrace?.dump(1)).toContain('timeline.state');
    await expect(window.__agentOverflowUiTrace?.flush()).resolves.toBe('/tmp/ui-render.jsonl');

    window.__agentOverflowUiTrace?.clear();
    expect(window.__agentOverflowUiTrace?.records()).toEqual([]);

    window.__agentOverflowUiTrace?.disable();
    expect(isUiRenderTraceEnabled()).toBe(false);
  });

  it('Ctrl+Shift+B writes a user.bugReport marker, bookmarks the trace, and copies the bookmark path', async () => {
    setBindingMock('AppendUIRenderTraceBatch', async () => '/tmp/ui-render.jsonl');
    const bookmarkPath = '/tmp/ui-trace/bookmarks/bug-report-20260519T000000Z.jsonl';
    setBindingMock('BookmarkUIRenderTrace', async () => bookmarkPath);
    let clipboardText = '';
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText: vi.fn(async (text: string) => { clipboardText = text; }) },
    });
    installUiRenderTraceApi(uiTraceFile);
    window.__agentOverflowUiTrace?.enable();

    // Stand in for the timeline's stick-state hook so the marker carries
    // something distinctive.
    setBugReportStickState(() => ({ marker: 'sentinel' }));
    window.history.pushState(null, '', '/trace?t=supersecret&access_token=access456&safe=1');

    // Synthesize Ctrl+Shift+B.
    const event = new KeyboardEvent('keydown', {
      ctrlKey: true,
      shiftKey: true,
      code: 'KeyB',
      bubbles: true,
      cancelable: true,
    });
    window.dispatchEvent(event);

    // The handler is async (flush + bookmark + clipboard); wait a tick.
    await new Promise<void>((resolve) => setTimeout(resolve, 0));

    const records = getUiRenderTraceRecords();
    const marker = records.find((r) => r.label === 'user.bugReport');
    expect(marker).toBeDefined();
    expect((marker!.data as { stickState: { marker: string } }).stickState.marker)
      .toBe('sentinel');
    expect(JSON.stringify(marker)).toContain('t=[redacted]&access_token=[redacted]&safe=1');
    expect(JSON.stringify(marker)).not.toContain('supersecret');
    expect(JSON.stringify(marker)).not.toContain('access456');
    expect(clipboardText).toBe(bookmarkPath);
  });

  it('Ctrl+Shift+B emits each armed recording frame as its own correlated line, not inline in the marker', async () => {
    // Regression guard: folding the whole ~80-frame rolling buffer into the
    // marker's `data` blew the 64KiB per-line trace cap, so the marker was
    // dropped as __droppedOversize and every capture came back empty. Frames must
    // go to separate `user.bugReportRecFrame` lines correlated by recId.
    setBindingMock('AppendUIRenderTraceBatch', async () => '/tmp/ui-render.jsonl');
    setBindingMock('BookmarkUIRenderTrace', async () => '/tmp/bookmark.jsonl');
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText: vi.fn(async () => {}) },
    });
    installUiRenderTraceApi(uiTraceFile);
    window.__agentOverflowUiTrace?.enable();

    // Arm the real recorder on one probed pane and take three frames.
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    let sample = 0;
    const uninstall = installPaneGeometryProbe('main', () => ({ bottomRenderedIndex: sample++ }) as unknown as PaneGeometrySnapshot);
    setPaneGeometryRecording(true);
    vi.advanceTimersByTime(200);
    setPaneGeometryRecording(false);
    const frames = getPaneGeometryRecording();
    expect(frames).toHaveLength(3);
    vi.useRealTimers();

    window.dispatchEvent(new KeyboardEvent('keydown', {
      ctrlKey: true, shiftKey: true, code: 'KeyB', bubbles: true, cancelable: true,
    }));
    await new Promise<void>((resolve) => setTimeout(resolve, 0));

    const records = getUiRenderTraceRecords();
    const marker = records.find((r) => r.label === 'user.bugReport');
    expect(marker).toBeDefined();
    const recId = (marker!.data as { capturedAt: number }).capturedAt;
    // Marker carries only the count and the one live dump, not the frames.
    expect((marker!.data as { paneGeometryRecordingFrames: number }).paneGeometryRecordingFrames).toBe(3);
    expect((marker!.data as { paneGeometry: unknown }).paneGeometry).toEqual({ main: { bottomRenderedIndex: 3 } });
    expect(JSON.stringify(marker)).not.toMatch(/"bottomRenderedIndex":[012]\b/);

    // Three frame lines, each correlated to the marker and carrying its payload.
    const frameLines = records.filter((r) => r.label === 'user.bugReportRecFrame');
    expect(frameLines).toHaveLength(3);
    expect(frameLines.every((r) => (r.data as { recId: number }).recId === recId)).toBe(true);
    expect(frameLines.map((r) => (r.data as { t: number }).t)).toEqual(frames.map((frame) => frame.t));
    expect((frameLines[0]!.data as { panes: { main?: unknown } }).panes.main).toBeDefined();
    uninstall();
  });

  it('Ctrl+Shift+Y toggles the pane-geometry recorder only while a pane probe is installed', () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    const info = vi.spyOn(console, 'info').mockImplementation(() => {});
    installUiRenderTraceApi(uiTraceFile);
    const pressY = () => window.dispatchEvent(new KeyboardEvent('keydown', {
      ctrlKey: true, shiftKey: true, code: 'KeyY', bubbles: true, cancelable: true,
    }));

    pressY();
    expect(info).toHaveBeenLastCalledWith(expect.stringContaining('probe not active'));
    expect(getPaneGeometryRecording()).toEqual([]);

    const uninstall = installPaneGeometryProbe('main', () => ({ bottomRenderedIndex: 1 }) as unknown as PaneGeometrySnapshot);
    pressY();
    expect(info).toHaveBeenLastCalledWith(expect.stringContaining('recording ON'));
    expect(getPaneGeometryRecording()).toHaveLength(1);
    pressY();
    expect(info).toHaveBeenLastCalledWith(expect.stringContaining('recording OFF'));
    uninstall();
    pressY();
    expect(info).toHaveBeenLastCalledWith(expect.stringContaining('probe not active'));
  });

  it('Ctrl+Shift+B falls back to the live trace path when bookmarking fails', async () => {
    setBindingMock('AppendUIRenderTraceBatch', async () => '/tmp/ui-render.jsonl');
    setBindingMock('BookmarkUIRenderTrace', async () => {
      throw new Error('disk full');
    });
    let clipboardText = '';
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText: vi.fn(async (text: string) => { clipboardText = text; }) },
    });
    installUiRenderTraceApi(uiTraceFile);
    window.__agentOverflowUiTrace?.enable();

    const event = new KeyboardEvent('keydown', {
      ctrlKey: true,
      shiftKey: true,
      code: 'KeyB',
      bubbles: true,
      cancelable: true,
    });
    window.dispatchEvent(event);

    await new Promise<void>((resolve) => setTimeout(resolve, 0));

    // Falls back to the live trace path so the user can still locate
    // the marker even if the bookmark copy failed.
    expect(clipboardText).toBe('/tmp/ui-render.jsonl');
  });
});
