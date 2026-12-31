import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PEEK_LEAVE_GRACE_MS, PEEK_OPEN_DWELL_MS, PEEK_SWITCH_DWELL_MS } from '../../pageTiming';
import { createSidebarPeekIntent, type SidebarPeekIntent } from './sidebarPeek';

describe('createSidebarPeekIntent', () => {
  let open: ReturnType<typeof vi.fn<(target: string, tile: HTMLElement) => void>>;
  let close: ReturnType<typeof vi.fn<() => void>>;
  let current: string | null;
  let held: boolean;
  let intent: SidebarPeekIntent<string>;
  let tileA: HTMLElement;
  let tileB: HTMLElement;

  const mouse = (buttons = 0) => ({ pointerType: 'mouse', buttons });

  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    current = null;
    held = false;
    tileA = document.createElement('button');
    tileB = document.createElement('button');
    open = vi.fn<(target: string, tile: HTMLElement) => void>((target) => { current = target; });
    close = vi.fn<() => void>(() => { current = null; });
    intent = createSidebarPeekIntent<string>({
      open,
      close,
      isScopedOpen: () => current !== null,
      isShowing: (target) => current === target,
      held: () => held,
    });
  });

  afterEach(() => {
    intent.dispose();
    vi.useRealTimers();
  });

  it('opens a tile peek after the open dwell and ignores non-mouse or pressed pointers', () => {
    intent.tileHover({ pointerType: 'touch', buttons: 0 }, 'a', tileA);
    intent.tileHover(mouse(1), 'a', tileA);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS * 2);
    expect(open).not.toHaveBeenCalled();

    intent.tileHover(mouse(), 'a', tileA);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS - 1);
    expect(open).not.toHaveBeenCalled();
    vi.advanceTimersByTime(1);
    expect(open).toHaveBeenCalledExactlyOnceWith('a', tileA);
  });

  it('leaving before the dwell opens nothing', () => {
    intent.tileHover(mouse(), 'a', tileA);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS - 1);
    intent.tileLeave({ pointerType: 'mouse' });
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS * 2);
    expect(open).not.toHaveBeenCalled();
  });

  it('switches between tiles on the shorter switch dwell, and panelEnter cancels a diagonal clip', () => {
    current = 'a';
    intent.tileHover(mouse(), 'b', tileB);
    vi.advanceTimersByTime(PEEK_SWITCH_DWELL_MS - 1);
    expect(open).not.toHaveBeenCalled();
    // Moving diagonally across tile B into card A cancels the switch.
    intent.panelEnter();
    vi.advanceTimersByTime(PEEK_SWITCH_DWELL_MS * 2);
    expect(open).not.toHaveBeenCalled();

    // Resting on tile B switches after PEEK_SWITCH_DWELL_MS.
    intent.tileHover(mouse(), 'b', tileB);
    vi.advanceTimersByTime(PEEK_SWITCH_DWELL_MS);
    expect(open).toHaveBeenCalledExactlyOnceWith('b', tileB);
  });

  it('cancelHover drops a pending dwell without closing an open peek', () => {
    current = 'a';
    intent.tileHover(mouse(), 'b', tileB);
    intent.cancelHover();
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS * 2);
    expect(open).not.toHaveBeenCalled();
    expect(close).not.toHaveBeenCalled();
  });

  it('closes after the grace once nothing holds it', () => {
    intent.release();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS - 1);
    expect(close).not.toHaveBeenCalled();
    vi.advanceTimersByTime(1);
    expect(close).toHaveBeenCalledTimes(1);
  });

  it('stays while held, arms no stale grace while held, and gives a full grace on actual departure', () => {
    held = true;
    // Simulates an airspace registration firing release() at t=0 while the pointer is still on the tile.
    intent.release();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS - 10);
    held = false;
    intent.release();
    // Leaving 140ms after open must still give the full grace to cross the gap, not just 10ms.
    vi.advanceTimersByTime(30);
    expect(close).not.toHaveBeenCalled();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS - 31);
    expect(close).not.toHaveBeenCalled();
    vi.advanceTimersByTime(1);
    expect(close).toHaveBeenCalledTimes(1);
  });

  it('coming back during the grace keeps it open', () => {
    intent.release();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS - 1);
    intent.panelEnter();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    expect(close).not.toHaveBeenCalled();
  });

  it('closeNow closes at once and drops both a pending dwell and close', () => {
    intent.tileHover(mouse(), 'a', tileA);
    intent.release();
    intent.closeNow();
    expect(close).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS + PEEK_LEAVE_GRACE_MS);
    expect(open).not.toHaveBeenCalled();
    expect(close).toHaveBeenCalledTimes(1);
  });

  it('dispose cancels pending timers', () => {
    intent.tileHover(mouse(), 'a', tileA);
    intent.release();
    intent.dispose();
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS + PEEK_LEAVE_GRACE_MS);
    expect(open).not.toHaveBeenCalled();
    expect(close).not.toHaveBeenCalled();
  });
});
