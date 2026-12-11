import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setBindingMock } from '../../test/mocks/bindings-app';
import {
  claimLocalReadMarker,
  pendingLocalReadMarker,
  withLocalReadMarker,
} from './threadReadWrites';
import {
  MARK_THREADS_READ_LIMIT,
  getThreadById,
  markThreadRead,
  markThreadUnread,
  dropThreadsForDetachedBackend,
  markThreadsRead,
  persistThreadRead,
  removeDeletedThread,
  replaceAllThreads,
  replaceThread,
} from './threads.svelte';
import { noteThreadRowFrame } from './threadRowFrames';
import { noteProject, noteThread } from '../transport/entityIndex';
import { draftPlaceholderId } from '../utils/draftPlaceholderId';
import { getPinnedBackend } from '../transport/backends';
import { methodNotFound } from '../../test/helpers/olderComputer';
import { syncThreadRow } from './eventsThreadRows';
import type { Thread } from '../types/models';
import { __attachBackendForTest } from '../transport/backends';
import { HOME_BACKEND } from '../transport/backendKey';
import { threadScopeGrant } from '../transport/entityScopes';
import { __resetScopesForTest, pageGrantsKnown, setPageGrantsFromBootstrap } from '../transport/scopes';
import { OBSERVE_SCOPES, grantBackendScopes, resetToLocalPage, revokeBackendScopes } from '../../test/helpers/scopes';

function mkThread(id: string, lastReadAt: number | undefined): Thread {
  return {
    id,
    projectId: 'project-1',
    title: id,
    provider: 'claude',
    workspacePath: '/tmp/ws',
    createdAt: 0,
    updatedAt: 0,
    lastReadAt,
  } as Thread;
}

describe('threadReadWrites', () => {
  beforeEach(() => {
    replaceAllThreads([]);
  });

  it('reports no claim for a thread nobody is writing', () => {
    expect(pendingLocalReadMarker('thread-1')).toEqual({ held: false, lastReadAt: undefined });
  });

  it('answers the value the claim was opened at, epoch 0 included', () => {
    const release = claimLocalReadMarker('thread-1', 0);
    expect(pendingLocalReadMarker('thread-1')).toEqual({ held: true, lastReadAt: 0 });
    release();
    expect(pendingLocalReadMarker('thread-1').held).toBe(false);
  });

  it('keeps the claim while a second overlapping write is outstanding', () => {
    // A read-mark settling under a mark-unread must not clear the
    // mark-unread's claim: the newest value is the one that wins, and
    // the last release is the one that ends the claim.
    const releaseRead = claimLocalReadMarker('thread-1', 900);
    const releaseUnread = claimLocalReadMarker('thread-1', 0);
    releaseRead();
    expect(pendingLocalReadMarker('thread-1')).toEqual({ held: true, lastReadAt: 0 });
    releaseUnread();
    expect(pendingLocalReadMarker('thread-1').held).toBe(false);
  });

  it('ignores a second release from the same caller', () => {
    const release = claimLocalReadMarker('thread-1', 0);
    const other = claimLocalReadMarker('thread-1', 0);
    release();
    release();
    expect(pendingLocalReadMarker('thread-1').held).toBe(true);
    other();
    expect(pendingLocalReadMarker('thread-1').held).toBe(false);
  });

  it('releases the claim when the write throws', async () => {
    await expect(withLocalReadMarker('thread-1', 0, async () => {
      throw new Error('nope');
    })).rejects.toThrow('nope');
    expect(pendingLocalReadMarker('thread-1').held).toBe(false);
  });

  it('holds the claim across the mark-unread RPC and its local patch', async () => {
    replaceAllThreads([mkThread('thread-1', 900)]);
    let duringRpc: ReturnType<typeof pendingLocalReadMarker> | undefined;
    setBindingMock('MarkThreadUnread', async () => {
      duringRpc = pendingLocalReadMarker('thread-1');
    });

    await markThreadUnread('thread-1');

    expect(duringRpc).toEqual({ held: true, lastReadAt: 0 });
    expect(getThreadById('thread-1')?.lastReadAt).toBe(0);
    expect(pendingLocalReadMarker('thread-1').held).toBe(false);
  });

  it('holds the claim at the stamp being persisted while mark-read is in flight', async () => {
    let duringRpc: ReturnType<typeof pendingLocalReadMarker> | undefined;
    setBindingMock('MarkThreadReadShown', async () => {
      duringRpc = pendingLocalReadMarker('thread-1');
    });

    await markThreadRead('thread-1', 1_234, 1_234);

    expect(duringRpc).toEqual({ held: true, lastReadAt: 1_234 });
    expect(pendingLocalReadMarker('thread-1').held).toBe(false);
  });

  // After a transfer the new owner's rows are the authority: a read still
  // in flight to the old owner does not hold the marker against them, and
  // its release does not drop a claim a later write took.
  it('lets a row from the thread\'s new owner win over a read in flight to the old one', async () => {
    replaceAllThreads([mkThread('t-moved', 100)]);
    noteThread('t-moved', 'home', 1);
    let settle!: () => void;
    setBindingMock('MarkThreadReadShown', () => new Promise<void>((resolve) => { settle = resolve; }));
    const read = markThreadRead('t-moved', 1_234, 1_234);
    expect(pendingLocalReadMarker('t-moved')).toEqual({ held: true, lastReadAt: 1_234 });

    noteThread('t-moved', 'laptop', 2);
    expect(pendingLocalReadMarker('t-moved').held).toBe(false);
    expect(syncThreadRow({ ...mkThread('t-moved', 0), ownershipEpoch: 2 }).lastReadAt).toBe(0);

    const release = claimLocalReadMarker('t-moved', 2_000);
    settle();
    await read;
    expect(pendingLocalReadMarker('t-moved')).toEqual({ held: true, lastReadAt: 2_000 });
    release();
  });

  // A computer without MarkThreadReadShown answers method_not_found; its
  // MarkThreadRead fallback goes to that same computer.
  it('sends the older computer\'s fallback read to the computer that refused', async () => {
    replaceAllThreads([mkThread('t-laptop', 100)]);
    noteThread('t-laptop', 'laptop', 1);
    const pins: (string | null)[] = [];
    setBindingMock('MarkThreadReadShown', async () => { throw methodNotFound(); });
    setBindingMock('MarkThreadRead', async () => { pins.push(getPinnedBackend()); return null; });

    await markThreadRead('t-laptop', 1_234, 1_234);

    expect(pins).toEqual(['laptop']);
  });

  it('swallows a failed read stamp and still releases the claim', async () => {
    setBindingMock('MarkThreadReadShown', async () => {
      throw new Error('offline');
    });

    await expect(markThreadRead('thread-1', 1_234, 1_234)).resolves.toBeUndefined();
    expect(pendingLocalReadMarker('thread-1').held).toBe(false);
  });
  it('splits Mark All Read into calls the backend takes, and keeps the rows of a call that worked when another fails', async () => {
    const threads = Array.from({ length: MARK_THREADS_READ_LIMIT + 1 }, (_, i) => ({
      ...mkThread(`t${i}`, 0),
      latestTurnCompletedAt: 100,
    }));
    replaceAllThreads(threads);
    const calls: string[][] = [];
    setBindingMock('MarkThreadsRead', async (ids: string[]) => {
      calls.push(ids);
      if (calls.length === 1) throw new Error('first call failed');
      return ids.map((id) => ({ ...mkThread(id, 200), latestTurnCompletedAt: 100 }));
    });

    await expect(markThreadsRead(threads)).rejects.toThrow('first call failed');
    expect(calls.map((ids) => ids.length)).toEqual([MARK_THREADS_READ_LIMIT, 1]);
    expect(getThreadById(`t${MARK_THREADS_READ_LIMIT}`)?.lastReadAt).toBe(200);
    expect(getThreadById('t0')?.lastReadAt).toBe(0);
    expect(pendingLocalReadMarker('t0').held).toBe(false);
    expect(pendingLocalReadMarker(`t${MARK_THREADS_READ_LIMIT}`).held).toBe(false);
  });
  it('counts a pending attention flag as something Mark All Read reads, and claims past it', async () => {
    replaceAllThreads([
      { ...mkThread('flagged', 500), latestTurnCompletedAt: 100, attention: { kind: 'review', reason: 'r', at: Date.now() + 60_000 } },
      { ...mkThread('read', 500), latestTurnCompletedAt: 100, attention: { kind: 'review', reason: 'r', at: 400 } },
    ]);
    let claimed: ReturnType<typeof pendingLocalReadMarker> | undefined;
    const calls: string[][] = [];
    setBindingMock('MarkThreadsRead', async (ids: string[]) => {
      calls.push(ids);
      claimed = pendingLocalReadMarker('flagged');
      return [];
    });

    await markThreadsRead([getThreadById('flagged')!, getThreadById('read')!]);
    expect(calls).toEqual([['flagged']]);
    expect(claimed?.held).toBe(true);
    expect(claimed?.lastReadAt).toBe(getThreadById('flagged')!.attention!.at);
  });
  it('keeps a whole-row frame that landed during Mark All Read over the older reply', async () => {
    replaceAllThreads([
      { ...mkThread('framed', 0), latestTurnCompletedAt: 100 },
      { ...mkThread('quiet', 0), latestTurnCompletedAt: 100 },
    ]);
    setBindingMock('MarkThreadsRead', async (ids: string[]) => {
      // A frame for 'framed' arrives mid-call: marked unread again elsewhere.
      noteThreadRowFrame('framed');
      replaceThread({ ...mkThread('framed', 0), latestTurnCompletedAt: 300 });
      return ids.map((id) => ({ ...mkThread(id, 200), latestTurnCompletedAt: 100 }));
    });

    await markThreadsRead([getThreadById('framed')!, getThreadById('quiet')!]);
    expect(getThreadById('framed')?.lastReadAt).toBe(0);
    expect(getThreadById('framed')?.latestTurnCompletedAt).toBe(300);
    expect(getThreadById('quiet')?.lastReadAt).toBe(200);
  });
});

describe('persistThreadRead', () => {
  const LAPTOP = 'laptop';

  beforeEach(() => {
    __attachBackendForTest({
      id: LAPTOP,
      backendId: '99999999-8888-4777-8666-555555555555',
      name: 'Laptop',
      wsUrl: 'ws://localhost:3000/ws/backend/laptop',
      bootstrapUrl: '/bootstrap/laptop.json',
    }, {
      callByID: async () => null,
      callByName: async () => null,
      subscribe: () => () => undefined,
      installStepUpProver: () => undefined,
      setLease: () => undefined,
      setWatchedThreads: () => undefined,
      getStatus: () => ({ status: 'connected', nextAttemptAt: null }),
      onStatusChange: () => () => undefined,
      getHello: () => null,
      onHelloChange: () => () => undefined,
      onReplay: () => () => undefined,
      close: () => undefined,
    } as never);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    revokeBackendScopes(LAPTOP);
    resetToLocalPage();
  });

  // Each write's thread and shown time, held in flight until the test
  // settles it.
  function heldWrites() {
    const targets: string[] = [];
    const calls: Array<[string, number]> = [];
    const settles: Array<() => void> = [];
    setBindingMock('MarkThreadReadShown', (id: string, shownAt: number) => {
      targets.push(id);
      calls.push([id, shownAt]);
      return new Promise<void>((settle) => { settles.push(settle); });
    });
    return {
      targets,
      calls,
      async settleAll() {
        while (settles.length > 0) {
          settles.shift()!();
          for (let i = 0; i < 4; i += 1) await Promise.resolve();
        }
      },
    };
  }

  it.each([
    ['moves to another computer', () => noteThread('t-move', HOME_BACKEND, 2)],
    ['is detached with its computer', () => dropThreadsForDetachedBackend(['t-move'])],
  ] as const)('drops a read owed to a thread that %s, and never sends it to the new owner', async (_case, leave) => {
    resetToLocalPage();
    await grantBackendScopes(LAPTOP, [...OBSERVE_SCOPES, 'threads:operate']);
    noteThread('t-move', LAPTOP, 1);
    const writes = heldWrites();

    persistThreadRead('t-move', 1_000, 1_000);
    persistThreadRead('t-move', 1_100, 1_100);
    expect(writes.targets).toEqual(['t-move']);

    leave();
    await writes.settleAll();
    expect(writes.targets).toEqual(['t-move']);

    // A read earned after the move is the new computer's own.
    persistThreadRead('t-move', 1_200, 1_200);
    expect(writes.targets).toEqual(['t-move', 't-move']);
    await writes.settleAll();
  });

  // Mark unread on this screen drops a read it earned and has not sent: sent
  // after the unread, it would clear the pill again. The write in flight
  // keeps its slot, so a read earned after the unread still follows it.
  it('drops an unsent read when this screen marks the thread unread, and still queues a later one', async () => {
    noteThread('t-unread', HOME_BACKEND, 1);
    const writes = heldWrites();
    setBindingMock('MarkThreadUnread', async () => undefined);

    persistThreadRead('t-unread', 1_000, 1_000);
    persistThreadRead('t-unread', 1_100, 1_100);
    expect(writes.targets).toEqual(['t-unread']);

    await markThreadUnread('t-unread');
    await writes.settleAll();
    expect(writes.targets).toEqual(['t-unread']);

    persistThreadRead('t-unread', 1_200, 1_200);
    expect(writes.targets).toEqual(['t-unread', 't-unread']);
    await writes.settleAll();
  });

  // The read Mark unread dropped (a flag at 1_300) does not come back with
  // a later read whose target is smaller (the flag lowered meanwhile): that
  // read is sent with its own times.
  it('sends a read earned after Mark unread with its own target, not the dropped one', async () => {
    noteThread('t-lowered', HOME_BACKEND, 1);
    const writes = heldWrites();
    setBindingMock('MarkThreadUnread', async () => undefined);

    persistThreadRead('t-lowered', 1_000, 1_000);
    persistThreadRead('t-lowered', 1_300, 1_300);
    await markThreadUnread('t-lowered');
    persistThreadRead('t-lowered', 1_100, 1_100);
    expect(writes.calls).toEqual([['t-lowered', 1_000]]);

    await writes.settleAll();
    expect(writes.calls).toEqual([['t-lowered', 1_000], ['t-lowered', 1_100]]);
  });

  // A placeholder routes through the project its id names, so with that
  // project known its read would be sent, for a row that never existed.
  it('queues no read for a new thread\'s draft placeholder', async () => {
    noteProject('project-1', HOME_BACKEND);
    const writes = heldWrites();
    const placeholder = draftPlaceholderId('pane-1', 'project-1', 'chat');

    persistThreadRead(placeholder, 0, 0);
    await new Promise((settle) => setTimeout(settle, 0));

    expect(writes.targets).toEqual([]);
  });

  // A deleted thread takes its owed read with it: the grant wait ends, so
  // the manifest answering later sends nothing for a thread that is gone.
  it('drops the read a deleted thread owes while it waits for its grant', async () => {
    __resetScopesForTest();
    noteThread('t-deleted', LAPTOP);
    const writes = heldWrites();

    persistThreadRead('t-deleted', 1_000, 1_000);
    expect(writes.targets).toEqual([]);
    removeDeletedThread('t-deleted');

    await grantBackendScopes(LAPTOP, [...OBSERVE_SCOPES, 'threads:operate']);
    setPageGrantsFromBootstrap(false);
    await new Promise((settle) => setTimeout(settle, 0));
    expect(writes.targets).toEqual([]);
  });

  // The thread's computer has answered its grant but the page's own
  // manifest has not. The wait must hold until the manifest answers, not
  // wake on the thread's grant and re-arm itself on every microtask.
  it('waits for the page manifest when the thread computer already grants the read, then sends once', async () => {
    __resetScopesForTest();
    await grantBackendScopes(LAPTOP, [...OBSERVE_SCOPES, 'threads:operate']);
    noteThread('t-remote', LAPTOP);
    expect(pageGrantsKnown()).toBe(false);
    expect(threadScopeGrant('threads:operate', 't-remote')).toBe('granted');
    const writes = heldWrites();
    // Count microtasks, and stop forwarding them past a bound so a wait
    // that re-arms itself fails here instead of starving the worker.
    let microtasks = 0;
    const forward = queueMicrotask;
    vi.stubGlobal('queueMicrotask', (task: () => void) => {
      microtasks += 1;
      if (microtasks <= 1_000) forward(task);
    });

    persistThreadRead('t-remote', 1_000, 1_000);
    await new Promise((settle) => setTimeout(settle, 0));
    await new Promise((settle) => setTimeout(settle, 0));
    expect(microtasks).toBeLessThan(50);
    expect(writes.targets).toEqual([]);
    vi.unstubAllGlobals();

    setPageGrantsFromBootstrap(false);
    await vi.waitFor(() => expect(writes.targets).toEqual(['t-remote']));
    await new Promise((settle) => setTimeout(settle, 0));
    expect(writes.targets).toEqual(['t-remote']);
    await writes.settleAll();
  });
});
