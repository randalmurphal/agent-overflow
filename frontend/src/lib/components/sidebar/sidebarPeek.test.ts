import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PEEK_LEAVE_GRACE_MS } from '../../pageTiming';
import { createSidebarPeekIntent, type SidebarPeekIntent } from './sidebarPeek';

describe('createSidebarPeekIntent', () => {
  let close: ReturnType<typeof vi.fn<() => void>>;
  let held: boolean;
  let intent: SidebarPeekIntent;

  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    close = vi.fn<() => void>();
    held = false;
    intent = createSidebarPeekIntent({ close, held: () => held });
  });

  afterEach(() => {
    intent.dispose();
    vi.useRealTimers();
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

  it('closeNow closes at once and drops a pending close', () => {
    intent.release();
    intent.closeNow();
    expect(close).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    expect(close).toHaveBeenCalledTimes(1);
  });

  it('dispose cancels a pending close', () => {
    intent.release();
    intent.dispose();
    vi.advanceTimersByTime(PEEK_LEAVE_GRACE_MS);
    expect(close).not.toHaveBeenCalled();
  });
});
