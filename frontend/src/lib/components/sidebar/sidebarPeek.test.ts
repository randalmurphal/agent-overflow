import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PEEK_LEAVE_GRACE_MS, PEEK_OPEN_DWELL_MS } from '../../pageTiming';
import { createSidebarPeekIntent, type SidebarPeekIntent } from './sidebarPeek';

const MOUSE = { pointerType: 'mouse', buttons: 0 } as const;

describe('createSidebarPeekIntent', () => {
  let open: ReturnType<typeof vi.fn<() => void>>;
  let close: ReturnType<typeof vi.fn<() => void>>;
  let held: boolean;
  let intent: SidebarPeekIntent;

  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    open = vi.fn<() => void>();
    close = vi.fn<() => void>();
    held = false;
    intent = createSidebarPeekIntent({ open, close, held: () => held });
  });

  afterEach(() => {
    intent.dispose();
    vi.useRealTimers();
  });

  it('opens after the dwell on the rail, not before', () => {
    intent.railHover(MOUSE, false);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS - 1);
    expect(open).not.toHaveBeenCalled();
    vi.advanceTimersByTime(1);
    expect(open).toHaveBeenCalledTimes(1);
  });

  it('a pointer crossing the rail never opens it', () => {
    intent.railHover(MOUSE, false);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS - 1);
    intent.railLeave();
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    expect(open).not.toHaveBeenCalled();
  });

  it.each([
    ['touch', { pointerType: 'touch', buttons: 0 }],
    ['pen', { pointerType: 'pen', buttons: 0 }],
    ['a mouse mid-drag', { pointerType: 'mouse', buttons: 1 }],
  ] as const)('ignores %s', (_title, event) => {
    intent.railHover(event, false);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    expect(open).not.toHaveBeenCalled();
  });

  it('moving within the rail does not restart the dwell', () => {
    intent.railHover(MOUSE, false);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS - 1);
    intent.railHover(MOUSE, false);
    vi.advanceTimersByTime(1);
    expect(open).toHaveBeenCalledTimes(1);
  });

  it('resting on the Expand button never opens it; moving off it onto the rail starts the dwell', () => {
    intent.railHover(MOUSE, true);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS * 4);
    expect(open).not.toHaveBeenCalled();
    intent.railHover(MOUSE, false);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS - 1);
    expect(open).not.toHaveBeenCalled();
    vi.advanceTimersByTime(1);
    expect(open).toHaveBeenCalledTimes(1);
  });

  it('moving onto the Expand button before the dwell runs out cancels it', () => {
    intent.railHover(MOUSE, false);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS - 1);
    intent.railHover(MOUSE, true);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    expect(open).not.toHaveBeenCalled();
  });

  it('after closing under the pointer, waits for the pointer to leave the rail', () => {
    intent.suppressUntilRailLeave();
    expect(intent.suppressed).toBe(true);
    intent.railHover(MOUSE, false);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS * 4);
    expect(open).not.toHaveBeenCalled();
    intent.railLeave();
    expect(intent.suppressed).toBe(false);
    intent.railHover(MOUSE, false);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    expect(open).toHaveBeenCalledTimes(1);
  });

  it('a pointer seen away from the rail lifts the wait too', () => {
    intent.suppressUntilRailLeave();
    intent.pointerAwayFromRail();
    intent.railHover(MOUSE, false);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    expect(open).toHaveBeenCalledTimes(1);
  });

  it('closes after the grace once nothing holds it', () => {
    intent.release();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS - 1);
    expect(close).not.toHaveBeenCalled();
    vi.advanceTimersByTime(1);
    expect(close).toHaveBeenCalledTimes(1);
  });

  it('stays while held and closes on a later release', () => {
    held = true;
    intent.release();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    expect(close).not.toHaveBeenCalled();
    held = false;
    intent.release();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    expect(close).toHaveBeenCalledTimes(1);
  });

  it('coming back during the grace keeps it open', () => {
    intent.release();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS - 1);
    intent.panelEnter();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    expect(close).not.toHaveBeenCalled();
  });

  it('closeNow drops a pending dwell and closes at once', () => {
    intent.railHover(MOUSE, false);
    intent.closeNow();
    expect(close).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS);
    expect(open).not.toHaveBeenCalled();
  });

  it('dispose cancels pending timers', () => {
    intent.railHover(MOUSE, false);
    intent.release();
    intent.dispose();
    vi.advanceTimersByTime(PEEK_OPEN_DWELL_MS + PEEK_LEAVE_GRACE_MS);
    expect(open).not.toHaveBeenCalled();
    expect(close).not.toHaveBeenCalled();
  });
});
