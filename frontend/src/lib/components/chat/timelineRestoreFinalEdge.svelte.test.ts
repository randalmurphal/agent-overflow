import { describe, expect, it, vi } from 'vitest';
import type { ThreadPane } from '../../stores/thread.svelte';
import { createUseStickToBottomController } from '../../utils/scroll/index.svelte';
import { createTimelineRestore } from './timelineRestore.svelte';

function makeHarness(threadId: string) {
  const persistSizePriorsExact = vi.fn();
  const stick = createUseStickToBottomController();

  const restore = createTimelineRestore({
    // An empty, settled thread: `maybeRestoreAfterFlush` takes its
    // no-rows branch, which is enough to make the module consider the
    // thread restored — the only precondition the destroy path has.
    getPane: () =>
      ({ threadId, scrollStateKey: threadId, items: [], loading: false }) as unknown as ThreadPane,
    stick,
    getListRef: () => undefined,
    getScrollEl: () => undefined,
    getRevealedNodes: () => [],
    getGroupedNodes: () => [],
    windowVerified: () => true,
    resolveTimelineNode: () => null,
    persistSizePriorsExact,
    resetAutoLoadGates: () => {},
  });

  return { restore, persistSizePriorsExact };
}

describe('timeline restore final edges', () => {
  it('captures size priors exactly on unmount', () => {
    const h = makeHarness('thread-destroy');
    h.restore.maybeRestoreAfterFlush();
    expect(h.restore.restoredThreadId).toBe('thread-destroy');
    h.persistSizePriorsExact.mockClear();

    h.restore.saveSnapshotOnDestroy();

    expect(h.persistSizePriorsExact).toHaveBeenCalledTimes(1);
  });

  it('captures nothing on unmount before the thread has been restored', () => {
    // The guard the position snapshot already carries, and for the same
    // reason: nothing has been measured under this thread yet, so a capture
    // would replace its stored entry with an empty one.
    const h = makeHarness('thread-never-restored');

    h.restore.saveSnapshotOnDestroy();

    expect(h.persistSizePriorsExact).not.toHaveBeenCalled();
  });
});
