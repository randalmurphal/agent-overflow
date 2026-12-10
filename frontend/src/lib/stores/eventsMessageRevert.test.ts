import { applyTurnStarted, applyTurnCompleted } from './eventsProvider';
import {
  applyItemStreamEvent,
  fenceConversationSnapshot,
  flushItemEventQueue,
  resetItemEventQueue,
  survivesRevertedTurnEvent,
} from './eventsItemStream';
// The `user_message:reverted` fan-out: resend markers, idempotence, fencing,
// and the composer draft it leaves alone. The truncation itself is covered
// end-to-end in events.test.ts.

import { beforeEach, describe, expect, it, vi } from 'vitest';
import {
  applyUserMessageReverted,
  consumeResendRevertMarker,
  onUserMessageReverted,
} from './eventsMessageRevert';
import { removeDeletedThread, removeThread } from './threads.svelte';
import {
  registerComposerDraft,
} from './composerDraftRegistry.svelte';
import type { ComposerDraftStore } from './composerDraft.svelte';
import {
  isThreadWorking,
  projectSendStarted,
} from './threadStatuses.svelte';
import { buildPane, makeItem, makeThread } from '../../test/helpers/chat';
import { resetRegistry } from '../../test/resetRegistry';
import { getConnectionId } from '../transport/clientIdentity';

import { threadItemCache } from './threadItemCache';
import type { ThreadPane } from './thread.svelte';
import {
  beginThreadInterrupt,
  finishThreadInterrupt,
  isThreadInterruptPending,
} from './threadInterruptState.svelte';
import { ABSORBED_AFTER_MEMBER_RULE } from '../utils/activityRunSpans';

function stubDraft(): { draft: ComposerDraftStore; reloadFromBackend: ReturnType<typeof vi.fn> } {
  const reloadFromBackend = vi.fn(async () => {});
  return {
    reloadFromBackend,
    draft: { reloadFromBackend } as unknown as ComposerDraftStore,
  };
}

async function seedPane(): Promise<ThreadPane> {
  const pane = await buildPane(makeThread({ id: 'thread-a' }));
  pane.upsertItems([
    makeItem({ id: 'u:0', threadId: 'thread-a', turnIndex: 0, kind: 'user_text', role: 'user' }),
    makeItem({ id: 'u:1', threadId: 'thread-a', turnIndex: 1, kind: 'user_text', role: 'user' }),
  ]);
  return pane;
}

describe('applyUserMessageReverted', () => {
  beforeEach(() => {
    resetItemEventQueue();
  });

  it('drops every cached copy of the pre-cut window', async () => {
    await seedPane();
    // A window cached under a PRE-cut stamp plus a POST-cut stamp is the
    // one shape that could answer `fresh` over rows the backend removed.
    threadItemCache.set('thread-a', {
      items: [makeItem({ id: 'u:1', threadId: 'thread-a', turnIndex: 1 })],
      oldestLoadedTurnIndex: 0,
      newestLoadedTurnIndex: 1,
      hasMoreHistory: false,
      hasMoreNewer: false,
      latestSettledTurn: null, activityRunRule: ABSORBED_AFTER_MEMBER_RULE,
      historyStamp: { epoch: 1, rev: 5, attested: true },
    });

    applyUserMessageReverted({
      threadId: 'thread-a',
      userItemId: 'u:1',
      turnIndex: 1,
      historyEpoch: 2,
      historyRev: 9,
    });

    expect(threadItemCache.get('thread-a')).toBeNull();
    // Adopted in memory only — never attested, so it can never be
    // persisted into the replica.
  });

  it('records a consumable marker only for a pending-resend revert', async () => {
    await seedPane();
    // A revert that is not an edit-and-resend (an older backend's): no
    // marker — a later saga failure on this thread must not be misread as
    // committed.
    applyUserMessageReverted({ threadId: 'thread-a', userItemId: 'u:1', turnIndex: 1 });
    expect(consumeResendRevertMarker('thread-a', 'u:1')).toBe(false);

    applyUserMessageReverted({
      threadId: 'thread-a',
      userItemId: 'u:1',
      turnIndex: 1,
      draftPendingResend: true,
    });
    // Keyed by thread AND item: consuming a DIFFERENT anchor's marker
    // answers false and leaves this one intact. (Under the old
    // thread-wide slot it would have stolen it, and the flow that was
    // actually reverting would then classify its own committed revert as
    // "nothing happened".)
    expect(consumeResendRevertMarker('thread-a', 'u:0')).toBe(false);
    expect(consumeResendRevertMarker('thread-a', 'u:1')).toBe(true);
    // Consumed: a second read answers false.
    expect(consumeResendRevertMarker('thread-a', 'u:1')).toBe(false);
  });

  it('records a marker only for a saga this page load started', async () => {
    await seedPane();
    // Another screen ran the edit-and-resend. The cut is a fact about the
    // thread and this client applies it, but "did MY revert commit" is a
    // different question and the answer here is no. Recording it would
    // let a later guard rejection on this anchor read as a committed
    // revert and send the failure handler down the recovery branch.
    applyUserMessageReverted({
      threadId: 'thread-a',
      userItemId: 'u:1',
      turnIndex: 1,
      draftPendingResend: true,
      connectionId: 'some-other-connection',
    });
    expect(consumeResendRevertMarker('thread-a', 'u:1')).toBe(false);

    applyUserMessageReverted({
      threadId: 'thread-a',
      userItemId: 'u:2',
      turnIndex: 2,
      draftPendingResend: true,
      connectionId: getConnectionId(),
    });
    expect(consumeResendRevertMarker('thread-a', 'u:2')).toBe(true);
  });

  it('retires a thread\'s older markers when any newer revert lands', async () => {
    await seedPane();
    applyUserMessageReverted({
      threadId: 'thread-a',
      userItemId: 'u:1',
      turnIndex: 1,
      draftPendingResend: true,
    });
    // A newer revert on the same thread — here one that is not a resend,
    // which records nothing itself. The older saga's marker describes a
    // conversation shape that no longer exists, and nothing local will
    // ever consume a marker set by ANOTHER connected client's revert, so
    // the sweep is what keeps it from answering a later, unrelated
    // failure on the same anchor.
    applyUserMessageReverted({ threadId: 'thread-a', userItemId: 'u:0', turnIndex: 0 });
    expect(consumeResendRevertMarker('thread-a', 'u:1')).toBe(false);
  });

  it('keeps markers on different threads independent', async () => {
    await seedPane();
    for (const threadId of ['thread-a', 'thread-b']) {
      applyUserMessageReverted({
        threadId,
        userItemId: 'u:1',
        turnIndex: 1,
        draftPendingResend: true,
      });
    }
    // thread-b's revert must not sweep thread-a's marker: the sweep is
    // per-thread, and two panes on two threads are the ordinary case.
    expect(consumeResendRevertMarker('thread-a', 'u:1')).toBe(true);
    expect(consumeResendRevertMarker('thread-b', 'u:1')).toBe(true);
  });

  it('leaves the composer draft alone for a revert without the resend flag', async () => {
    const pane = await seedPane();
    const { draft, reloadFromBackend } = stubDraft();
    registerComposerDraft(pane.paneId, draft);

    applyUserMessageReverted({ threadId: 'thread-a', userItemId: 'u:1', turnIndex: 1 });

    expect(pane.items.map((it) => it.id)).toEqual(['u:0']);
    expect(reloadFromBackend).not.toHaveBeenCalled();
  });

  it('ignores duplicate and stale cuts after Send reopens', async () => {
    const pane = await seedPane();
    const token = beginThreadInterrupt('thread-a')!;
    const cut = {
      threadId: 'thread-a',
      userItemId: 'u:1',
      turnIndex: 1,
      historyEpoch: 3,
      historyRev: 12,
    };

    // The RPC response applies the committed cut and releases Send.
    applyUserMessageReverted(cut);
    finishThreadInterrupt('thread-a', token);
    expect(isThreadInterruptPending('thread-a')).toBe(false);

    // The resent message's row legitimately reuses the reverted identity.
    pane.upsertItem(makeItem({
      id: 'u:1',
      threadId: 'thread-a',
      turnIndex: 1,
      kind: 'user_text',
      role: 'user',
      summary: 'resent prompt',
    }));
    projectSendStarted('thread-a');

    // The coalesced event for the same cut can arrive after that click. Its
    // history stamp identifies it as the already-applied mutation.
    applyUserMessageReverted(cut);

    expect(pane.items.find((item) => item.id === 'u:1')?.summary).toBe('resent prompt');
    expect(isThreadWorking('thread-a')).toBe(true);

    // A response from an older operation can also arrive after a newer cut.
    // Its lower rev belongs to history this client has already passed.
    applyUserMessageReverted({
      ...cut,
      historyEpoch: 2,
      historyRev: 11,
    });

    expect(pane.items.find((item) => item.id === 'u:1')?.summary).toBe('resent prompt');
    expect(isThreadWorking('thread-a')).toBe(true);
  });

  it('leaves the composer alone while a resend is pending', async () => {
    const pane = await seedPane();
    const { draft, reloadFromBackend } = stubDraft();
    registerComposerDraft(pane.paneId, draft);

    applyUserMessageReverted({
      threadId: 'thread-a',
      userItemId: 'u:1',
      turnIndex: 1,
      draftPendingResend: true,
    });

    // The cut still happens — only the draft row is off-limits, because
    // it is the saga's transient crash copy and not composer content.
    expect(pane.items.map((it) => it.id)).toEqual(['u:0']);
    expect(reloadFromBackend).not.toHaveBeenCalled();
  });

  it('cuts every pane on the thread while a resend is pending, and no other', async () => {
    // The draftPendingResend skip is per-EVENT, not per-pane: a second
    // pane on the same thread must still be truncated (its timeline
    // backs the same SQLite rows), and a pane on another thread must be
    // left entirely alone.
    const paneA = await buildPane(makeThread({ id: 'thread-a' }), [], 'pane-a');
    const paneB = await buildPane(makeThread({ id: 'thread-a' }), [], 'pane-b');
    const paneOther = await buildPane(makeThread({ id: 'thread-b' }), [], 'pane-other');
    for (const pane of [paneA, paneB]) {
      pane.upsertItems([
        makeItem({ id: 'u:0', threadId: 'thread-a', turnIndex: 0, kind: 'user_text', role: 'user' }),
        makeItem({ id: 'u:1', threadId: 'thread-a', turnIndex: 1, kind: 'user_text', role: 'user' }),
      ]);
    }
    paneOther.upsertItems([
      makeItem({ id: 'o:1', threadId: 'thread-b', turnIndex: 1, kind: 'user_text', role: 'user' }),
    ]);
    const drafts = [paneA, paneB, paneOther].map((pane) => {
      const stub = stubDraft();
      registerComposerDraft(pane.paneId, stub.draft);
      return stub;
    });

    applyUserMessageReverted({
      threadId: 'thread-a',
      userItemId: 'u:1',
      turnIndex: 1,
      draftPendingResend: true,
    });

    expect(paneA.items.map((it) => it.id)).toEqual(['u:0']);
    expect(paneB.items.map((it) => it.id)).toEqual(['u:0']);
    expect(paneOther.items.map((it) => it.id)).toEqual(['o:1']);
    for (const { reloadFromBackend } of drafts) {
      expect(reloadFromBackend).not.toHaveBeenCalled();
    }
  });

  it('keeps the anchor turn prefix the backend kept, on every pane', async () => {
    // Claude's item-granular cut keeps rows that share the anchor's turn
    // at a lower item index. The event names them; re-deriving the rule
    // in UI code is what this pins against.
    const paneA = await buildPane(makeThread({ id: 'thread-a' }), [], 'pane-a');
    const paneB = await buildPane(makeThread({ id: 'thread-a' }), [], 'pane-b');
    for (const pane of [paneA, paneB]) {
      pane.upsertItems([
        makeItem({ id: 'u:0', threadId: 'thread-a', turnIndex: 0, itemIndex: 0, kind: 'user_text', role: 'user' }),
        makeItem({ id: 'k:0', threadId: 'thread-a', turnIndex: 1, itemIndex: 0, kind: 'user_text', role: 'user' }),
        makeItem({ id: 'k:1', threadId: 'thread-a', turnIndex: 1, itemIndex: 1, kind: 'assistant_text', role: 'assistant' }),
        makeItem({ id: 'u:1', threadId: 'thread-a', turnIndex: 1, itemIndex: 2, kind: 'user_text', role: 'user' }),
      ]);
    }

    applyUserMessageReverted({
      threadId: 'thread-a',
      userItemId: 'u:1',
      turnIndex: 1,
      keptAnchorTurnItemIds: ['k:0', 'k:1'],
      draftPendingResend: true,
    });

    expect(paneA.items.map((it) => it.id)).toEqual(['u:0', 'k:0', 'k:1']);
    expect(paneB.items.map((it) => it.id)).toEqual(['u:0', 'k:0', 'k:1']);
  });
  it('fences queued and delayed pre-cut frames while preserving the replacement', async () => {
    const pane = await seedPane();
    const old = makeItem({ id: 'old-output', threadId: 'thread-a', turnIndex: 1, itemIndex: 1, kind: 'assistant_text' });
    applyItemStreamEvent({ action: 'upsert', threadId: 'thread-a', item: old }, 10);
    const replacement = makeItem({ id: 'new-user', threadId: 'thread-a', turnIndex: 1, kind: 'user_text', role: 'user' });
    const cut = { threadId: 'thread-a', userItemId: 'u:1', turnIndex: 1, historyEpoch: 2, historyRev: 20, itemEventSequence: 11, draftPendingResend: true, replacement };
    applyUserMessageReverted(cut);
    expect(pane.getItemById('new-user')).toBeDefined();
    expect(pane.getItemById('u:1')).toBeUndefined();
    // RPC cut before the delayed transport event and its older item frames.
    applyItemStreamEvent({ action: 'upsert', threadId: 'thread-a', item: old }, 11);
    applyItemStreamEvent({ action: 'upsert', threadId: 'thread-a', item: replacement }, 12);
    flushItemEventQueue();
    applyUserMessageReverted(cut);
    expect(pane.getItemById('old-output')).toBeUndefined();
    expect(pane.items.filter((item) => item.id === 'new-user')).toHaveLength(1);
    expect(pane.getItemById('u:0')).toBeDefined();
    expect(isThreadWorking('thread-a')).toBe(true);
  });

  it('fences an unsequenced frame the queue already held when the cut arrived', async () => {
    const pane = await seedPane();
    const old = makeItem({ id: 'old-output', threadId: 'thread-a', turnIndex: 1, itemIndex: 1, kind: 'assistant_text' });
    applyItemStreamEvent({ action: 'upsert', threadId: 'thread-a', item: old });
    applyUserMessageReverted({ threadId: 'thread-a', userItemId: 'u:1', turnIndex: 1, historyEpoch: 2, historyRev: 20, itemEventSequence: 11 });
    const later = makeItem({ id: 'new-output', threadId: 'thread-a', turnIndex: 1, itemIndex: 2, kind: 'assistant_text' });
    applyItemStreamEvent({ action: 'upsert', threadId: 'thread-a', item: later }, 12);
    flushItemEventQueue();
    expect(pane.getItemById('old-output')).toBeUndefined();
    expect(pane.getItemById('new-output')).toBeDefined();
  });

});

it('fences turn events that arrive after the RPC cut and allows the replacement turn', async () => {
  resetItemEventQueue();
  const pane = await seedPane();
  applyUserMessageReverted({ threadId: 'thread-a', userItemId: 'u:1', turnIndex: 1,
    historyRev: 30, historyEpoch: 1, itemEventSequence: 10, turnStartedSequence: 8, turnCompletedSequence: 7 });
  applyTurnStarted({ threadId: 'thread-a', turnId: 'old', turnIndex: 1, startedAt: 1 }, 8);
  expect(isThreadWorking('thread-a')).toBe(false);
  applyTurnStarted({ threadId: 'thread-a', turnId: 'new', turnIndex: 1, startedAt: 2 }, 9);
  expect(isThreadWorking('thread-a')).toBe(true);
  applyTurnCompleted({ threadId: 'thread-a', turnId: 'old', turnIndex: 1, startedAt: 1, completedAt: 3, aborted: true } as any, 7);
  expect(isThreadWorking('thread-a')).toBe(true);
  expect(pane.latestSettledTurn?.turnId).not.toBe('old');
});

it('drops resend markers and revert revision tracking on permanent delete, while archive preserves them', async () => {
  resetItemEventQueue();
  await seedPane();
  const seen: number[] = [];
  const off = onUserMessageReverted((cut) => seen.push(cut.historyRev ?? 0));
  try {
    applyUserMessageReverted({
      threadId: 'thread-a', userItemId: 'u:1', turnIndex: 1,
      historyEpoch: 1, historyRev: 10, draftPendingResend: true,
    });
    expect(seen).toEqual([10]);

    // Archive preserves both the resend marker and the revision dedup watermark.
    removeThread('thread-a');
    applyUserMessageReverted({
      threadId: 'thread-a', userItemId: 'u:1', turnIndex: 1,
      historyEpoch: 1, historyRev: 10,
    });
    expect(seen).toEqual([10]);

    // Permanent delete clears both the pending resend marker and the applied revision.
    removeDeletedThread('thread-a');
    expect(consumeResendRevertMarker('thread-a', 'u:1')).toBe(false);
    applyUserMessageReverted({
      threadId: 'thread-a', userItemId: 'u:1', turnIndex: 1,
      historyEpoch: 1, historyRev: 10,
    });
    expect(seen).toEqual([10, 10]);
  } finally {
    off();
  }
});

// The thread-removed observer is acquired on the first fence and released by
// the reset, so the run after it proves the next fence installs it again.
it('drops a removed thread\'s fence, before and after a reset', async () => {
  const run = () => {
    fenceConversationSnapshot('thread-cut', 10, { turnStartedSequence: 8 });
    expect(survivesRevertedTurnEvent('thread-cut', 'turnStartedSequence', 5)).toBe(false);
    removeThread('thread-cut');
    expect(survivesRevertedTurnEvent('thread-cut', 'turnStartedSequence', 5)).toBe(true);
  };
  run();
  expect(await resetRegistry.reset()).toEqual([]); // as between two tests
  run();
});
