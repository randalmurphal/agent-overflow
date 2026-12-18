import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { afterAll, describe, expect, it } from 'vitest';
import { confirmBackgroundKill, pendingBackgroundKillConfirmation } from './backgroundKillConfirmation.svelte';
import { flushSync } from 'svelte';
import { probeReactivity } from '../../test/helpers/reactivity.svelte';
import {
  __sendsPendingOrderForTest,
  applySendsPendingFrame,
  beginThreadLiveStateHydration,
  clearThreadStatus,
  finishThreadLiveStateHydration,
  getActiveTurn,
  getStoppingTurn,
  hydrateTurn,
  projectTurnStopping,
  getThreadStatus,
  getThreadWaitingOn,
  hasPendingSend,
  interactiveRequestsRevision,
  isThreadLiveStateHydrating,
  isThreadLiveStateHydrationCurrent,
  isThreadWorking,
  projectApprovalRequest,
  projectApprovalResolution,
  projectReaderMessageSent,
  projectSendResolved,
  projectSendStarted,
  projectThreadViewed,
  projectThreadError,
  projectThreadReverted,
  projectTurnCompleted,
  projectTurnStarted,
  projectUserInputRequest,
  projectUserInputResolution,
  projectTurnStopRequested,
  restoreRefusedTurnStop,
  sameActiveTurn,
  settleTurnStopRequest,
} from './threadStatuses.svelte';
import {
  confirmFlushedByUserItemId,
  getFlushedForThread,
  getQueueForThread,
  markItemsFlushed,
  replaceQueueForThread,
  type QueueItem,
} from './sendQueue.svelte';
import { __setTransportHelloForTest } from './transportStatus.svelte';
import { forgetThread, noteThread } from '../transport/entityIndex';
import type { TransportHello } from '../transport/wsClient';

// Test-only convenience helper: build a QueueItem from a partial
// shape and replace the thread's Zone 1 mirror with it. Test code
// used to call `enqueue(threadId, draft)` to drive the old
// frontend-owned queue; in the new architecture Zone 1 mirrors
// backend state, so tests seed it via replaceQueueForThread directly.
function seedQueueItem(threadId: string, partial: Partial<QueueItem> & { message: string }): void {
  const item: QueueItem = {
    id: partial.id ?? `queue:${Math.random().toString(36).slice(2)}`,
    threadId,
    message: partial.message,
    attachmentIds: partial.attachmentIds ?? [],
    sourceProposedPlan: partial.sourceProposedPlan ?? null,
    revisionSourceProposedPlan: partial.revisionSourceProposedPlan ?? null,
    revisionSourceCommentIds: partial.revisionSourceCommentIds,
    enqueuedAt: partial.enqueuedAt ?? Date.now(),
  };
  const current = getQueueForThread(threadId);
  replaceQueueForThread(threadId, [...current, item]);
}

describe('the optimistic clear of a Stop and its refusal', () => {

  it('clears the turn as interrupted, puts it back on a refusal, and a later real completion still ends it', () => {
    projectTurnStarted('t1', 'turn-1', 0, 5);
    const stopped = projectTurnStopRequested('t1');
    expect(stopped).toEqual({ turnId: 'turn-1', turnIndex: 0, startedAt: 5 });
    expect(getActiveTurn('t1')).toBeNull();
    expect(getThreadStatus('t1')).toBe('interrupted');

    restoreRefusedTurnStop('t1', stopped);
    expect(getActiveTurn('t1')).toEqual({ turnId: 'turn-1', turnIndex: 0, startedAt: 5 });
    expect(getThreadStatus('t1')).toBe('running');
    // Restored once: the handle is spent.
    projectTurnCompleted('t1', 'turn-1', { aborted: true });
    restoreRefusedTurnStop('t1', stopped);
    expect(getActiveTurn('t1')).toBeNull();

    projectTurnStarted('t1', 'turn-2', 1, 6);
    projectTurnCompleted('t1', 'turn-2');
    expect(getThreadStatus('t1')).toBe('idle');
    expect(projectTurnStopRequested('t1')).toBeNull();
    restoreRefusedTurnStop('t1', null);
    expect(getActiveTurn('t1')).toBeNull();
  });

  it('does not put a turn back once a canonical signal or a later Stop superseded the clear', () => {
    projectTurnStarted('t1', 'turn-1', 0, 5);
    const first = projectTurnStopRequested('t1');
    projectTurnCompleted('t1', 'turn-1');
    restoreRefusedTurnStop('t1', first);
    expect(getActiveTurn('t1')).toBeNull();
    expect(getThreadStatus('t1')).toBe('idle');

    projectTurnStarted('t1', 'turn-2', 1, 6);
    const stale = projectTurnStopRequested('t1');
    projectTurnStarted('t1', 'turn-3', 2, 7);
    restoreRefusedTurnStop('t1', stale);
    expect(getActiveTurn('t1')?.turnId).toBe('turn-3');

    const settled = projectTurnStopRequested('t1');
    settleTurnStopRequest('t1', settled);
    restoreRefusedTurnStop('t1', settled);
    expect(getActiveTurn('t1')).toBeNull();
    expect(getThreadStatus('t1')).toBe('interrupted');
  });

  it('settles the open background-kill question as "keep them" when its turn ends', async () => {
    projectTurnStarted('t1', 'turn-1', 0, 5);
    let ask = confirmBackgroundKill('t1', []);
    projectTurnCompleted('t1', 'stale-turn');
    expect(pendingBackgroundKillConfirmation()?.threadId).toBe('t1');
    projectTurnCompleted('t1', 'turn-1');
    await expect(ask).resolves.toBe(false);

    projectTurnStarted('t1', 'turn-2', 1, 6);
    ask = confirmBackgroundKill('t1', []);
    projectThreadReverted('t1');
    await expect(ask).resolves.toBe(false);

    projectTurnStarted('t1', 'turn-3', 2, 7);
    ask = confirmBackgroundKill('t1', []);
    clearThreadStatus('t1');
    await expect(ask).resolves.toBe(false);
    expect(pendingBackgroundKillConfirmation()).toBeNull();
  });
});

describe('threadStatuses store', () => {

  it('compares active turns by identity fields', () => {
    expect(sameActiveTurn(null, null)).toBe(true);
    expect(sameActiveTurn(null, { turnId: 't', turnIndex: 1, startedAt: 1 })).toBe(false);
    expect(sameActiveTurn(
      { turnId: 't', turnIndex: 1, startedAt: 1 },
      { turnId: 't', turnIndex: 1, startedAt: 1 },
    )).toBe(true);
    expect(sameActiveTurn(
      { turnId: 't', turnIndex: 1, startedAt: 1 },
      { turnId: 't', turnIndex: 2, startedAt: 1 },
    )).toBe(false);
  });

  // Invariant 22 is now structural: this store has no item-shaped entry
  // point left, so a persisted row cannot reach the working predicate at
  // all. What remains testable is that the attention badge it DOES accept
  // still says nothing about liveness.
  it('does not derive working from an attention badge', () => {
    projectThreadError('thread-1');

    expect(isThreadWorking('thread-1')).toBe(false);
    expect(getThreadStatus('thread-1')).toBe('error');
  });

  it('lets pending approvals dominate and resolves by requestId fallback', () => {
    projectTurnStarted('thread-1', 'turn-1', 0, 0);
    expect(getThreadStatus('thread-1')).toBe('running');

    projectApprovalRequest('thread-1', 'req-1');
    expect(getThreadStatus('thread-1')).toBe('pending-approval');

    projectApprovalResolution(undefined, 'req-1');
    expect(getThreadStatus('thread-1')).toBe('running');

    projectTurnCompleted('thread-1', 'turn-1');
    expect(getThreadStatus('thread-1')).toBe('idle');
  });

  it('names the spawner a routed prompt waits on, with its computer when it is on a paired one', () => {
    projectApprovalRequest('thread-1', 'req-1', undefined, { threadId: 'lead', title: 'Lead' });
    expect(getThreadWaitingOn('thread-1')).toBe('Lead');
    projectUserInputRequest('thread-2', 'req-2', { threadId: 'lead', title: 'Lead', computerId: 'studio-uuid', computerName: 'Studio' });
    expect(getThreadWaitingOn('thread-2')).toBe('Lead on Studio');
    projectApprovalRequest('thread-3', 'req-3', undefined, { threadId: 'lead', title: '', computerId: 'studio-uuid', computerName: 'Studio' });
    expect(getThreadWaitingOn('thread-3')).toBe('its agent on Studio');
  });

  it('holds error until the reader answers or a new turn starts', () => {
    projectThreadError('thread-1');
    expect(getThreadStatus('thread-1')).toBe('error');

    // The reader's own message supersedes the badge. WHICH user_text rows
    // count as the reader's is decided on the backend
    // (triage.userTextCountsAsThreadActivity) and arrives as a
    // thread:updated activity patch — a subagent's prompt and a wire-only
    // context injection never produce one, so they cannot reach here.
    projectReaderMessageSent('thread-1');
    expect(getThreadStatus('thread-1')).toBe('idle');

    projectThreadError('thread-1');
    projectTurnStarted('thread-1', 'turn-1', 0, 0);
    expect(getThreadStatus('thread-1')).toBe('running');
  });

  it('leaves a thread with no badge untouched when the reader sends', () => {
    projectReaderMessageSent('thread-1');
    expect(getThreadStatus('thread-1')).toBe('idle');
  });

  it('clears an error when the thread is viewed', () => {
    projectThreadError('thread-1');
    expect(getThreadStatus('thread-1')).toBe('error');

    projectThreadViewed('thread-1');

    expect(getThreadStatus('thread-1')).toBe('idle');
  });

  it('clears an interrupted turn when the thread is viewed', () => {
    projectTurnStarted('thread-1', 'turn-1', 0, 0);
    projectTurnCompleted('thread-1', 'turn-1', { aborted: true });
    expect(getThreadStatus('thread-1')).toBe('interrupted');

    projectThreadViewed('thread-1');

    expect(getThreadStatus('thread-1')).toBe('idle');
  });

  it('viewing a thread does not clear blocking action states', () => {
    projectTurnStarted('thread-1', 'turn-1', 0, 0);
    projectApprovalRequest('thread-1', 'req-1', 'command');
    projectThreadViewed('thread-1');
    expect(getThreadStatus('thread-1')).toBe('pending-approval');

    projectApprovalResolution('thread-1', 'req-1');
    projectUserInputRequest('thread-1', 'req-2');
    projectThreadViewed('thread-1');
    expect(getThreadStatus('thread-1')).toBe('awaiting-input');

    projectUserInputResolution('thread-1', 'req-2');
    projectTurnCompleted('thread-1', 'turn-1');
    projectApprovalRequest('thread-1', 'req-3', 'command');
    projectThreadViewed('thread-1');
    expect(getThreadStatus('thread-1')).toBe('pending-approval');
  });

  it('clears interrupted even when a higher-priority visible status masks it', () => {
    projectTurnStarted('thread-1', 'turn-1', 0, 0);
    projectTurnCompleted('thread-1', 'turn-1', { aborted: true });
    // Sends-pending working is the mask: unlike an approval request it does
    // not clear the interrupt itself, so this proves the VIEW cleared it
    // underneath rather than the mask having done it.
    applySendsPendingFrame({ threadId: 'thread-1', pending: true }, '', 1);
    expect(getThreadStatus('thread-1')).toBe('running');

    projectThreadViewed('thread-1');
    expect(getThreadStatus('thread-1')).toBe('running');

    applySendsPendingFrame({ threadId: 'thread-1', pending: false }, '', 2);
    expect(getThreadStatus('thread-1')).toBe('idle');
  });

  describe('optimistic send', () => {
    it('a new send clears a prior error state', () => {
      projectSendStarted('thread-1');
      projectSendResolved('thread-1', { error: true });
      expect(getThreadStatus('thread-1')).toBe('error');

      projectSendStarted('thread-1');
      expect(getThreadStatus('thread-1')).toBe('running');
    });

    it('turn_started supersedes the optimistic send flag', () => {
      projectSendStarted('thread-1');
      projectTurnStarted('thread-1', 'turn-1', 0, 0);
      // Even if the send flag is cleared later, the turn keeps running.
      projectSendResolved('thread-1');
      expect(getThreadStatus('thread-1')).toBe('running');
    });

    it('treats sends-pending as the working bridge between send and turn_started', () => {
      applySendsPendingFrame({ threadId: 'thread-1', pending: true }, '', 1);

      expect(isThreadWorking('thread-1')).toBe(true);
      expect(getThreadStatus('thread-1')).toBe('running');

      applySendsPendingFrame({ threadId: 'thread-1', pending: false }, '', 2);
      expect(isThreadWorking('thread-1')).toBe(false);
      expect(getThreadStatus('thread-1')).toBe('idle');
    });

    it('reveals an error that was masked by sends-pending working after it clears', () => {
      applySendsPendingFrame({ threadId: 'thread-1', pending: true }, '', 1);

      projectThreadError('thread-1');
      expect(getThreadStatus('thread-1')).toBe('running');

      applySendsPendingFrame({ threadId: 'thread-1', pending: false }, '', 2);
      expect(getThreadStatus('thread-1')).toBe('error');
    });

    it('reveals interrupted that was masked by sends-pending working after it clears', () => {
      applySendsPendingFrame({ threadId: 'thread-1', pending: true }, '', 1);

      projectTurnCompleted('thread-1', 'turn-1', { aborted: true });
      expect(getThreadStatus('thread-1')).toBe('running');

      applySendsPendingFrame({ threadId: 'thread-1', pending: false }, '', 2);
      expect(getThreadStatus('thread-1')).toBe('interrupted');
    });
  });

  describe('turn lifecycle', () => {
    it('ignores a late turn_started for a round that already completed', () => {
      projectTurnCompleted('thread-1', 'round-1');

      projectTurnStarted('thread-1', 'round-1', 0, 100);

      expect(getActiveTurn('thread-1')).toBeNull();
      expect(getThreadStatus('thread-1')).toBe('idle');
    });

    it('preserves a completed-before-started error state', () => {
      projectTurnCompleted('thread-1', 'round-1', { errorMessage: 'boom' });

      projectTurnStarted('thread-1', 'round-1', 0, 100);

      expect(getActiveTurn('thread-1')).toBeNull();
      expect(getThreadStatus('thread-1')).toBe('error');
    });

    it('turn with errorMessage flips to error', () => {
      projectTurnStarted('thread-1', 'turn-1', 0, 0);
      projectTurnCompleted('thread-1', 'turn-1', { errorMessage: 'boom' });
      expect(getThreadStatus('thread-1')).toBe('error');
    });

    it('starting a fresh turn clears a prior interrupted state', () => {
      projectTurnStarted('thread-1', 'turn-1', 0, 0);
      projectTurnCompleted('thread-1', 'turn-1', { aborted: true });
      expect(getThreadStatus('thread-1')).toBe('interrupted');

      projectTurnStarted('thread-1', 'turn-2', 0, 0);
      expect(getThreadStatus('thread-1')).toBe('running');
    });

    it('a provider error supersedes interrupted', () => {
      projectTurnStarted('thread-1', 'turn-1', 0, 0);
      projectTurnCompleted('thread-1', 'turn-1', { aborted: true });
      expect(getThreadStatus('thread-1')).toBe('interrupted');

      projectTurnStarted('thread-1', 'turn-2', 0, 0);
      projectTurnCompleted('thread-1', 'turn-2', { errorMessage: 'boom' });
      expect(getThreadStatus('thread-1')).toBe('error');
    });

    it('multiple concurrent turns keep running until both complete', () => {
      projectTurnStarted('thread-1', 'turn-a', 0, 0);
      projectTurnStarted('thread-1', 'turn-b', 0, 0);
      expect(getThreadStatus('thread-1')).toBe('running');

      projectTurnCompleted('thread-1', 'turn-a');
      expect(getThreadStatus('thread-1')).toBe('running');

      projectTurnCompleted('thread-1', 'turn-b');
      expect(getThreadStatus('thread-1')).toBe('idle');
    });

    it('flips off between wire rounds and re-flips on round 2', () => {
      // Pins the per-round emission cadence (see
      // docs/architecture/turn-lifecycle.md § Rounds and turns). The
      // backend emits one provider:turn_started/turn_completed pair per
      // round; a turn the model continues after a soft close carries two. Each round generates
      // a distinct turnId — round 1 ends, getActiveTurn returns null
      // (composer enabled, indicator off), round 2 starts with a new
      // id and re-flips the indicator on.
      expect(getThreadStatus('thread-1')).toBe('idle');
      projectTurnStarted('thread-1', 'round-1', 0, 1_000);
      expect(getThreadStatus('thread-1')).toBe('running');
      expect(getActiveTurn('thread-1')?.turnId).toBe('round-1');

      // Round 1 completes — the model handed off to backgrounded work.
      // Frontend sees no active turn during the gap.
      projectTurnCompleted('thread-1', 'round-1');
      expect(getThreadStatus('thread-1')).toBe('idle');
      expect(getActiveTurn('thread-1')).toBeNull();

      // Round 2 begins (Claude system.init re-emit after a
      // task_notification provoked another model call). Fresh
      // turnId — frontend treats it as a distinct active turn,
      // resets startedAt anchor for the elapsed-time timer.
      projectTurnStarted('thread-1', 'round-2', 0, 5_000);
      expect(getThreadStatus('thread-1')).toBe('running');
      const round2 = getActiveTurn('thread-1');
      expect(round2?.turnId).toBe('round-2');
      expect(round2?.startedAt).toBe(5_000);

      projectTurnCompleted('thread-1', 'round-2');
      expect(getActiveTurn('thread-1')).toBeNull();
    });

    it('round 2 turn_started replaces the round 1 entry without leaking', () => {
      // Defensive case: if the round 1 turn_completed somehow gets
      // dropped (transport hiccup, observer race), a round 2
      // turn_started must still take over the slot rather than
      // silently no-op. The idempotency guard keys on turnId — a
      // different id replaces the prior entry.
      projectTurnStarted('thread-1', 'round-1', 0, 1_000);
      expect(getActiveTurn('thread-1')?.turnId).toBe('round-1');

      projectTurnStarted('thread-1', 'round-2', 0, 5_000);
      expect(getActiveTurn('thread-1')?.turnId).toBe('round-2');
      expect(getActiveTurn('thread-1')?.startedAt).toBe(5_000);
    });

    it('duplicate turn_started for the same round preserves startedAt', () => {
      // Claude `system.init` resend after interrupt or Codex
      // turn/started replay can re-emit for the SAME round. The
      // existing-turnId guard preserves the original startedAt so
      // the elapsed-seconds counter stays monotonic.
      projectTurnStarted('thread-1', 'round-1', 0, 1_000);
      projectTurnStarted('thread-1', 'round-1', 0, 9_999);
      expect(getActiveTurn('thread-1')?.startedAt).toBe(1_000);
    });

    it('turn_completed for a non-matching turnId leaves activeTurn untouched', () => {
      // A late complete for a stale round id (e.g. the synthetic
      // truncate-then-real-result race surviving a thread teardown
      // and rebirth) must not clobber the current round's entry.
      projectTurnStarted('thread-1', 'round-2', 0, 5_000);
      projectTurnCompleted('thread-1', 'round-1');
      expect(getActiveTurn('thread-1')?.turnId).toBe('round-2');
    });
  });

  describe('awaiting-input user-input requests', () => {
    it('flips to awaiting-input for structured user input', () => {
      projectUserInputRequest('thread-1', 'req-1');
      expect(getThreadStatus('thread-1')).toBe('awaiting-input');

      projectUserInputResolution('thread-1', 'req-1');
      expect(getThreadStatus('thread-1')).toBe('idle');
    });

    it.each([
      ['mcp-elicitation is a blocking approval', 'mcp-elicitation'],
      ['command kind still resolves to pending-approval', 'command'],
      ['file-read kind still resolves to pending-approval', 'file-read'],
      ['file-change kind still resolves to pending-approval', 'file-change'],
      ['permission kind still resolves to pending-approval', 'permission'],
      ['missing kind defaults to pending-approval (safer fallback)', undefined],
    ] as const)('%s', (_name, kind) => {
      projectApprovalRequest('thread-1', 'req-1', kind);
      expect(getThreadStatus('thread-1')).toBe('pending-approval');
    });

    it('pending-approval dominates awaiting-input when both are outstanding', () => {
      projectUserInputRequest('thread-1', 'req-input');
      expect(getThreadStatus('thread-1')).toBe('awaiting-input');

      projectApprovalRequest('thread-1', 'req-cmd', 'command');
      expect(getThreadStatus('thread-1')).toBe('pending-approval');

      // Clearing the command approval drops back to awaiting-input.
      projectApprovalResolution('thread-1', 'req-cmd');
      expect(getThreadStatus('thread-1')).toBe('awaiting-input');
    });

    it('awaiting-input dominates a running turn', () => {
      projectTurnStarted('thread-1', 'turn-1', 0, 0);
      projectUserInputRequest('thread-1', 'req-1');
      expect(getThreadStatus('thread-1')).toBe('awaiting-input');
    });
  });

  // The plan-ready pill has no live mirror in this store any more: it is
  // resolved from the thread row's durable hasActionableProposedPlan by
  // resolveEffectiveThreadStatus, whose precedence against every live
  // status is covered in utils/threadStatusPill.test.ts. The backend keeps
  // that column current by broadcasting the row on thread:updated from
  // every proposed-plan write.

  describe('hasPendingSend', () => {
    it('hasPendingSend mirrors projectSendStarted / projectSendResolved', () => {
      expect(hasPendingSend('thread-1')).toBe(false);
      projectSendStarted('thread-1');
      expect(hasPendingSend('thread-1')).toBe(true);

      projectSendResolved('thread-1');
      expect(hasPendingSend('thread-1')).toBe(false);
    });

    it('hasPendingSend is false for null/undefined/empty thread ids', () => {
      projectSendStarted('thread-1');
      expect(hasPendingSend(null)).toBe(false);
      expect(hasPendingSend(undefined)).toBe(false);
      expect(hasPendingSend('')).toBe(false);
    });

    it('projectTurnStarted clears the pending-send flag (success drain path)', () => {
      projectSendStarted('thread-1');
      expect(hasPendingSend('thread-1')).toBe(true);

      projectTurnStarted('thread-1', 'turn-1', 0, 100);
      expect(hasPendingSend('thread-1')).toBe(false);
    });

    it('an error notice clears the pending-send bridge and exposes failure status', () => {
      projectSendStarted('thread-1');
      expect(getThreadStatus('thread-1')).toBe('running');

      projectThreadError('thread-1');

      expect(hasPendingSend('thread-1')).toBe(false);
      expect(getThreadStatus('thread-1')).toBe('error');
    });
  });

  describe('clearThreadStatus sweeps the send queue', () => {
    it('drops queued items for the cleared thread only', () => {
      seedQueueItem('thread-1', { message: 'queued for 1' });
      seedQueueItem('thread-2', { message: 'queued for 2' });

      clearThreadStatus('thread-1');
      expect(getQueueForThread('thread-1')).toEqual([]);
      // thread-2's queue is untouched — the sweep is per-thread.
      expect(getQueueForThread('thread-2').map((item) => item.message)).toEqual(['queued for 2']);
    });
  });

  describe('reactive granularity (per-thread turn boxes)', () => {
    // The active-turn registry churns once per wire round (set on
    // turn_started, clear on turn_completed). A reader for an IDLE
    // thread must not be invalidated by that churn on OTHER threads —
    // with a shared reactive map, every sidebar row and every idle
    // pane's working indicator re-evaluated on each round of any
    // streaming pane.
    it("another thread's turn rounds do not re-evaluate an idle thread's readers", () => {
      // A thread's FIRST-ever turn creates its box, which re-runs
      // missing-box readers once (the creation-version dependency).
      // Pay that one-time cost before probing so the assertions below
      // isolate the per-round behavior.
      projectTurnStarted('thread-busy', 'turn-0', 0, 500);
      projectTurnCompleted('thread-busy', 'turn-0');

      const working = probeReactivity(() => isThreadWorking('thread-idle'));
      const turn = probeReactivity(() => getActiveTurn('thread-idle'));
      try {
        expect(working.evaluations).toBe(1);
        expect(working.latest).toBe(false);
        expect(turn.evaluations).toBe(1);
        expect(turn.latest).toBeNull();

        // Wire rounds on the other thread reuse its box — no
        // cross-thread invalidation per round. (The old shared-map
        // version dependency re-ran every idle reader twice per round.)
        projectTurnStarted('thread-busy', 'turn-1', 1, 1000);
        flushSync();
        projectTurnCompleted('thread-busy', 'turn-1');
        flushSync();
        expect(working.evaluations).toBe(1);
        expect(turn.evaluations).toBe(1);

        // The same readers still fire for their OWN thread: its first
        // turn creates the box (one creation re-run), after which the
        // readers track the box value itself.
        projectTurnStarted('thread-idle', 'turn-2', 0, 2000);
        flushSync();
        expect(working.latest).toBe(true);
        expect(turn.latest?.turnId).toBe('turn-2');

        projectTurnCompleted('thread-idle', 'turn-2');
        flushSync();
        expect(working.latest).toBe(false);
        expect(turn.latest).toBeNull();
      } finally {
        working.dispose();
        turn.dispose();
      }
    });

    it('clearThreadStatus re-fires readers of the cleared thread once, then they track a fresh box', () => {
      projectTurnStarted('thread-1', 'turn-1', 0, 1000);
      const turn = probeReactivity(() => getActiveTurn('thread-1'));
      try {
        expect(turn.latest?.turnId).toBe('turn-1');

        clearThreadStatus('thread-1');
        flushSync();
        expect(turn.latest).toBeNull();

        // The reader re-subscribed through the replacement box, so a
        // post-clear turn start still reaches it.
        projectTurnStarted('thread-1', 'turn-2', 0, 2000);
        flushSync();
        expect(turn.latest?.turnId).toBe('turn-2');
      } finally {
        turn.dispose();
      }
    });
  });

  describe('reactive granularity (statuses / hydration / pending-send / queue registries)', () => {
    // The sibling structures adopted the same per-thread box registry
    // as the active-turn map: one thread's status flip, hydration
    // toggle, send start, or queue change must only re-run THAT
    // thread's readers. A reader whose thread has no box yet tracks the
    // registry's creation version (one re-run per box creation anywhere
    // — the documented cost), so each scenario warms every box its
    // reader touches before counting.
    function warmThreadBoxes(threadId: string): void {
      // statuses box (needs a non-idle write; idle-on-absent is a no-op).
      projectApprovalRequest(threadId, 'req-warm');
      projectApprovalResolution(threadId, 'req-warm');
      // active-turn + pending-send boxes.
      projectTurnStarted(threadId, 'turn-warm', 0, 500);
      projectTurnCompleted(threadId, 'turn-warm');
      projectSendStarted(threadId);
      projectSendResolved(threadId);
      // Both queue-zone boxes; drain them without dropping the boxes.
      seedQueueItem(threadId, { id: 'queue:warm', message: 'warm' });
      markItemsFlushed(threadId, [
        { queueItemId: 'queue:warm', userItemId: 'user:warm', message: 'warm' },
      ]);
      confirmFlushedByUserItemId(threadId, 'user:warm');
      flushSync();
    }

    it("status changes on one thread do not re-evaluate another thread's status reader", () => {
      warmThreadBoxes('thread-probe');
      const status = probeReactivity(() => getThreadStatus('thread-probe'));
      try {
        expect(status.evaluations).toBe(1);
        expect(status.latest).toBe('idle');

        projectApprovalRequest('thread-other', 'req-1');
        flushSync();
        projectApprovalResolution('thread-other', 'req-1');
        flushSync();
        projectSendStarted('thread-other');
        flushSync();
        projectSendResolved('thread-other', { error: true });
        flushSync();
        expect(status.evaluations).toBe(1);

        // Its own thread still updates.
        projectApprovalRequest('thread-probe', 'req-2');
        flushSync();
        expect(status.latest).toBe('pending-approval');
      } finally {
        status.dispose();
      }
    });

    it("hydration toggles on one thread do not re-evaluate another thread's hydration reader", () => {
      const token = beginThreadLiveStateHydration('thread-probe');
      finishThreadLiveStateHydration('thread-probe', token);
      const hydrating = probeReactivity(() => isThreadLiveStateHydrating('thread-probe'));
      try {
        expect(hydrating.evaluations).toBe(1);

        const otherToken = beginThreadLiveStateHydration('thread-other');
        flushSync();
        finishThreadLiveStateHydration('thread-other', otherToken);
        flushSync();
        expect(hydrating.evaluations).toBe(1);

        beginThreadLiveStateHydration('thread-probe');
        flushSync();
        expect(hydrating.latest).toBe(true);
      } finally {
        hydrating.dispose();
      }
    });

    it("queue and pending-send churn on one thread does not re-evaluate another thread's working reader", () => {
      warmThreadBoxes('thread-probe');
      const working = probeReactivity(() => isThreadWorking('thread-probe'));
      const baseline = working.evaluations;
      try {
        expect(working.latest).toBe(false);

        projectSendStarted('thread-other');
        flushSync();
        seedQueueItem('thread-other', { id: 'queue:1', message: 'queued' });
        flushSync();
        markItemsFlushed('thread-other', [
          { queueItemId: 'queue:1', userItemId: 'user:1', message: 'queued' },
        ]);
        flushSync();
        projectSendResolved('thread-other');
        flushSync();
        expect(working.evaluations).toBe(baseline);

        applySendsPendingFrame({ threadId: 'thread-probe', pending: true }, '', 1);
        flushSync();
        expect(working.latest).toBe(true);
      } finally {
        working.dispose();
      }
    });
  });

  describe('projectThreadReverted', () => {
    it('settles active turn, pending send, and both queue zones', () => {
      projectSendStarted('thread-1');
      projectTurnStarted('thread-1', 'turn-1', 0, 1000);
      seedQueueItem('thread-1', { id: 'queue:1', message: 'queued follow-up' });
      markItemsFlushed('thread-1', [
        { queueItemId: 'queue:2', userItemId: 'user:2', message: 'flushed, unconfirmed' },
      ]);
      expect(isThreadWorking('thread-1')).toBe(true);

      projectThreadReverted('thread-1');

      expect(isThreadWorking('thread-1')).toBe(false);
      expect(getActiveTurn('thread-1')).toBeNull();
      expect(hasPendingSend('thread-1')).toBe(false);
      expect(getQueueForThread('thread-1')).toHaveLength(0);
      expect(getFlushedForThread('thread-1')).toHaveLength(0);
      expect(getThreadStatus('thread-1')).toBe('idle');
    });

    it('blocks a late turn_started replay of the reverted turn', () => {
      projectTurnStarted('thread-1', 'turn-1', 0, 1000);
      projectThreadReverted('thread-1');

      // A turn_started already emitted before the backend's stopped-
      // thread gate flipped can still arrive after the revert; the
      // reverted turn id must not resurrect the working indicator.
      projectTurnStarted('thread-1', 'turn-1', 0, 1000);
      expect(getActiveTurn('thread-1')).toBeNull();
      expect(isThreadWorking('thread-1')).toBe(false);

      // A genuinely new turn (the resend) still lands normally.
      projectTurnStarted('thread-1', 'turn-2', 0, 2000);
      expect(getActiveTurn('thread-1')?.turnId).toBe('turn-2');
    });

    it('clears interrupted and error attention states', () => {
      projectTurnStarted('thread-1', 'turn-1', 0, 1000);
      projectTurnCompleted('thread-1', 'turn-1', { aborted: true });
      expect(getThreadStatus('thread-1')).toBe('interrupted');

      projectThreadReverted('thread-1');
      expect(getThreadStatus('thread-1')).toBe('idle');
    });

    it('clears pending approval and user-input registries', () => {
      projectApprovalRequest('thread-1', 'req-1');
      projectUserInputRequest('thread-1', 'req-2');
      expect(getThreadStatus('thread-1')).toBe('pending-approval');

      projectThreadReverted('thread-1');

      expect(getThreadStatus('thread-1')).toBe('idle');
      // The reverse requestId -> thread map is gone too: a late
      // resolution for the dead prompt must be a no-op, not a
      // resurrection via the fallback lookup.
      projectApprovalResolution(null, 'req-1');
      projectUserInputResolution(null, 'req-2');
      expect(getThreadStatus('thread-1')).toBe('idle');
    });

    it('invalidates in-flight live-state hydrations', () => {
      const token = beginThreadLiveStateHydration('thread-1');
      expect(isThreadLiveStateHydrationCurrent('thread-1', token)).toBe(true);

      projectThreadReverted('thread-1');

      // The pre-revert snapshot must fail its currency check when it
      // resolves, and the hydrating flag must not leak (its own finish
      // call will no-op on the token mismatch).
      expect(isThreadLiveStateHydrationCurrent('thread-1', token)).toBe(false);
      expect(isThreadLiveStateHydrating('thread-1')).toBe(false);
      finishThreadLiveStateHydration('thread-1', token);
      expect(isThreadLiveStateHydrating('thread-1')).toBe(false);
    });

    it('issues monotonic hydration tokens so an older visit settling late cannot cancel a newer hydration on the same thread', () => {
      const firstVisitToken = beginThreadLiveStateHydration('thread-a');
      const secondVisitToken = beginThreadLiveStateHydration('thread-a');
      finishThreadLiveStateHydration('thread-a', secondVisitToken);

      const thirdRefreshToken = beginThreadLiveStateHydration('thread-a');
      expect(thirdRefreshToken).not.toBe(firstVisitToken);
      expect(thirdRefreshToken).toBeGreaterThan(secondVisitToken);

      // The first visit settles late and runs its finally finish; it must NOT
      // clear or invalidate the active third refresh token.
      finishThreadLiveStateHydration('thread-a', firstVisitToken);
      expect(isThreadLiveStateHydrationCurrent('thread-a', thirdRefreshToken)).toBe(true);
      expect(isThreadLiveStateHydrating('thread-a')).toBe(true);

      finishThreadLiveStateHydration('thread-a', thirdRefreshToken);
      expect(isThreadLiveStateHydrating('thread-a')).toBe(false);
    });
  });
});

describe('the store between tests', () => {
  const sendsPendingHello: TransportHello = {
    protocolVersion: PROTOCOL_VERSION, capabilities: ['sends-pending.v1'], backendId: 'gpu', backendName: 'gpu', serverTimeMs: 0,
    clockSkewMs: 0, bundleId: '', bundleVersion: '', minShellBuild: 0, shellBuild: 0, launchId: 'launch-1',
  };
  let hydrationToken = 0;
  // Runs after the reset that follows the test, and nothing resets after
  // it, so it undoes what it starts.
  afterAll(() => {
    expect(getThreadStatus('errored')).toBe('idle');
    expect(getActiveTurn('working')).toBeNull();
    expect(hasPendingSend('sending')).toBe(false);
    expect(isThreadLiveStateHydrating('hydrating')).toBe(false);
    expect(isThreadLiveStateHydrationCurrent('hydrating', hydrationToken)).toBe(false);
    expect(getThreadWaitingOn('routed')).toBe('');
    expect(interactiveRequestsRevision('routed')).toBe(0);
    expect(__sendsPendingOrderForTest()).toEqual({ streams: 0, ahead: 0 });
    // The sends-pending answer is read only for a computer that publishes it.
    noteThread('remote', 'gpu', 1);
    __setTransportHelloForTest(sendsPendingHello, 'gpu');
    try {
      expect(isThreadWorking('remote')).toBe(false);
    } finally {
      __setTransportHelloForTest(null, 'gpu');
      forgetThread('remote');
    }
    // A reset does not rewind the token mint, so a token from before it
    // never matches one taken after.
    const token = beginThreadLiveStateHydration('hydrating');
    finishThreadLiveStateHydration('hydrating', token);
    expect(token).toBeGreaterThan(hydrationToken);
    expect(isThreadLiveStateHydrating('hydrating')).toBe(false);
  });

  it('a reset clears every registry and collection the store holds', () => {
    projectThreadError('errored');
    projectTurnStarted('working', 'turn-1', 0, 1);
    projectSendStarted('sending');
    hydrationToken = beginThreadLiveStateHydration('hydrating');
    projectApprovalRequest('routed', 'approval-1', undefined, { threadId: 'spawner', title: 'Planner' });
    noteThread('remote', 'gpu', 1);
    __setTransportHelloForTest(sendsPendingHello, 'gpu');
    applySendsPendingFrame({ threadId: 'remote', pending: true }, 'gpu', 1);

    expect(getThreadStatus('errored')).toBe('error');
    expect(getActiveTurn('working')).not.toBeNull();
    expect(hasPendingSend('sending')).toBe(true);
    expect(isThreadLiveStateHydrationCurrent('hydrating', hydrationToken)).toBe(true);
    expect(getThreadWaitingOn('routed')).toBe('Planner');
    expect(interactiveRequestsRevision('routed')).toBeGreaterThan(0);
    expect(isThreadWorking('remote')).toBe(true);
    expect(__sendsPendingOrderForTest().streams).toBe(1);
  });
});

describe('a Stop waiting for its provider terminal', () => {
  it('accepts the acknowledgement after the RPC and ignores a stale idle snapshot', () => {
    const id = 'late-stop';
    projectTurnStarted(id, 'one', 1, 1);
    const stopped = projectTurnStopRequested(id);
    settleTurnStopRequest(id, stopped);
    expect(getStoppingTurn(id)).toBeNull();
    projectTurnStopping(id, 'one');
    hydrateTurn(id, null, null, null);
    expect(getStoppingTurn(id)).toBe('one');
    hydrateTurn(id, null, null, 'one');
    projectTurnStopping(id, 'one');
    expect(getStoppingTurn(id)).toBeNull();
  });

  it('revokes a hydrated Stop on a new round and on revert', () => {
    const id = 'reloaded-stop';
    hydrateTurn(id, { threadId: id, turnId: 'one', turnIndex: 1, startedAt: 1, stopping: true }, null, null);
    expect(getStoppingTurn(id)).toBe('one');
    projectTurnStarted(id, 'two', 2, 2);
    projectTurnStopping(id, 'one');
    expect(getStoppingTurn(id)).toBeNull();
    projectTurnStopping(id, 'two');
    projectThreadReverted(id);
    expect(getStoppingTurn(id)).toBeNull();
  });
});

it.each(['refused', 'lost'])('keeps termination available after a second Stop is %s', (outcome) => {
  const id = 'second-stop-' + outcome;
  hydrateTurn(id, { threadId: id, turnId: 'one', turnIndex: 1, startedAt: 1, stopping: true }, null, null);
  const stopped = projectTurnStopRequested(id);
  if (outcome === 'refused') restoreRefusedTurnStop(id, stopped);
  else settleTurnStopRequest(id, stopped);
  expect(getStoppingTurn(id)).toBe('one');
  projectTurnCompleted(id, 'one');
  expect(getStoppingTurn(id)).toBeNull();
});
