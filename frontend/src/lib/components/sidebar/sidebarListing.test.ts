// Unit tests for readSidebarGroupJumpSnapshot: verifies visible-group
// ordering, empty-group skipping, the 9-target cap, search filtering, folded
// project focused-group preservation, and hidden Projects section behavior.

import { afterEach, describe, expect, it } from 'vitest';
import type { Project, Thread, ThreadGroup } from '../../types/models';
import { addProjectLocal } from '../../stores/projects.svelte';
import { replaceAllThreads } from '../../stores/threads.svelte';
import { upsertThreadGroup } from '../../stores/threadGroups.svelte';
import { setSidebarSectionExpanded } from '../../stores/sidebar.svelte';
import { setEntryExpanded } from '../../stores/sidebarEntryContinuity.svelte';
import { setThreadFilterQuery } from '../../stores/threadFilter.svelte';
import { createThreadPane } from '../../../test/helpers/paneFactory';
import { SIDEBAR_JUMP_LIMIT } from '../../stores/sidebarThreadOrder';
import { readSidebarCatalogs } from '../../../test/helpers/sidebarCatalogs';
import { resetStagedBackends, stageBackend } from '../../../test/helpers/backends';
import { applySettingsSnapshot } from '../../stores/settings.svelte';
import { setThreadStatus } from '../../stores/threadStatuses.svelte';
import { refreshThreadWorkerSummaries } from '../../stores/threadWorkerSummaries.svelte';
import { __setTransportStatusForTest } from '../../stores/transportStatus.svelte';
import { noteProject, noteThread } from '../../transport/entityIndex';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { readSidebarGroupJumpSnapshot, sidebarAttentionQueue } from './sidebarListing';

function mkProject(id: string, name = id, sortPosition = 0): Project {
  return {
    id,
    name,
    path: `/tmp/${id}`,
    sortPosition,
    createdAt: 0,
    updatedAt: 0,
    archived: false,
  };
}

function mkGroup(id: string, projectId: string, name: string, updatedAt = 0): ThreadGroup {
  return { id, projectId, name, createdAt: 0, updatedAt };
}

function mkThread(id: string, projectId: string, overrides: Partial<Thread> = {}): Thread {
  return {
    id,
    title: id,
    provider: 'claude',
    workspacePath: `/tmp/${projectId}`,
    projectPath: `/tmp/${projectId}`,
    projectId,
    mode: 'chat',
    model: 'claude-sonnet-4-6',
    createdAt: 0,
    updatedAt: 0,
    archived: false,
    ...overrides,
  };
}

describe('readSidebarGroupJumpSnapshot', () => {
  it('skips empty groups, caps groups and members at SIDEBAR_JUMP_LIMIT, and preserves focusedGroup when its project is folded', async () => {
    await readSidebarCatalogs();
    addProjectLocal(mkProject('p-open', 'OpenRepo', 0));
    addProjectLocal(mkProject('p-folded', 'FoldedRepo', 1));
    setEntryExpanded('p-open', true);
    setEntryExpanded('p-folded', false);

    // 11 non-empty groups + 1 empty group in the expanded project, with 11
    // members in the first group to exercise both caps.
    upsertThreadGroup(mkGroup('g-empty', 'p-open', 'Empty Group', 999));
    const threads: Thread[] = [];
    for (let g = 1; g <= 11; g += 1) {
      const gid = `g-${g}`;
      upsertThreadGroup(mkGroup(gid, 'p-open', `Group ${g}`, 200 - g));
      const count = g === 1 ? 11 : 1;
      for (let t = 1; t <= count; t += 1) {
        threads.push(mkThread(`${gid}-t-${t}`, 'p-open', {
          groupId: gid,
          title: `G${g} T${t}`,
          updatedAt: 1000 - g * 20 - t,
        }));
      }
    }

    // Group inside a folded project whose member is currently focused.
    upsertThreadGroup(mkGroup('g-folded', 'p-folded', 'Folded Group', 50));
    const foldedOne = mkThread('f-1', 'p-folded', { groupId: 'g-folded', title: 'Folded One', updatedAt: 500 });
    const foldedTwo = mkThread('f-2', 'p-folded', { groupId: 'g-folded', title: 'Folded Two', updatedAt: 400 });
    threads.push(foldedOne, foldedTwo);
    replaceAllThreads(threads);

    const pane = createThreadPane();
    pane.replaceThread(foldedOne);

    const snap = readSidebarGroupJumpSnapshot(pane);
    expect(snap.visibleGroups).toHaveLength(SIDEBAR_JUMP_LIMIT);
    expect(snap.visibleGroups.some((g) => g.id === 'g-empty')).toBe(false);
    expect(snap.visibleGroups.some((g) => g.id === 'g-folded')).toBe(false);
    expect(snap.visibleGroups[0].id).toBe('g-1');
    expect(snap.visibleGroups[0].memberCount).toBe(11);
    expect(snap.visibleGroups[0].threads).toHaveLength(SIDEBAR_JUMP_LIMIT);

    // Focused group is still resolved even though its project is folded.
    expect(snap.focusedGroup?.id).toBe('g-folded');
    expect(snap.focusedGroup?.threads.map((t) => t.id)).toEqual(['f-1', 'f-2']);
    expect(snap.focusedThreadId).toBe('f-1');
  });

  it('respects search filtering and hides visibleGroups when the Projects section is collapsed', async () => {
    await readSidebarCatalogs();
    addProjectLocal(mkProject('p-1', 'Repo', 0));
    setEntryExpanded('p-1', true);

    upsertThreadGroup(mkGroup('g-match', 'p-1', 'Porting', 200));
    upsertThreadGroup(mkGroup('g-other', 'p-1', 'Design', 100));
    const matchOne = mkThread('t-match', 'p-1', { groupId: 'g-match', title: 'Migrate store', updatedAt: 300 });
    const otherOne = mkThread('t-other', 'p-1', { groupId: 'g-other', title: 'Colors', updatedAt: 200 });
    replaceAllThreads([matchOne, otherOne]);

    const pane = createThreadPane();
    pane.replaceThread(matchOne);

    setThreadFilterQuery('migrate');
    const searched = readSidebarGroupJumpSnapshot(pane);
    expect(searched.visibleGroups.map((g) => g.id)).toEqual(['g-match']);
    expect(searched.visibleGroups[0].threads.map((t) => t.id)).toEqual(['t-match']);

    setThreadFilterQuery('');
    setSidebarSectionExpanded('projects', false);
    const hiddenSection = readSidebarGroupJumpSnapshot(pane);
    expect(hiddenSection.visibleGroups).toEqual([]);
    expect(hiddenSection.focusedGroup?.id).toBe('g-match');
  });
});

describe('sidebarAttentionQueue', () => {
  afterEach(() => {
    resetStagedBackends();
  });

  it('orders Tier A (waiting on you & blocked workers) before Tier B (unread), Assistants first, ignores search, and excludes failed/interrupted', async () => {
    __setTransportStatusForTest({ status: 'connected', nextAttemptAt: null });
    await readSidebarCatalogs();
    applySettingsSnapshot({ assistantsEnabled: true } as Parameters<typeof applySettingsSnapshot>[0]);
    addProjectLocal(mkProject('p-a', 'Alpha', 0));
    addProjectLocal(mkProject('p-b', 'Beta', 1));

    const assistantUnread = mkThread('asst-unread', 'p-a', {
      agentId: 'agent-1',
      latestTurnCompletedAt: 500,
      lastReadAt: 100,
      updatedAt: 500,
    });
    const assistantWaiting = mkThread('asst-wait', 'p-a', {
      agentId: 'agent-2',
      updatedAt: 400,
    });
    const alphaUnread = mkThread('alpha-unread', 'p-a', {
      latestTurnCompletedAt: 900,
      lastReadAt: 100,
      updatedAt: 900,
    });
    const alphaFailedUnread = mkThread('alpha-failed', 'p-a', {
      latestTurnCompletedAt: 850,
      lastReadAt: 100,
      updatedAt: 850,
    });
    const alphaInterruptedUnread = mkThread('alpha-interrupted', 'p-a', {
      latestTurnCompletedAt: 840,
      lastReadAt: 100,
      updatedAt: 840,
    });
    const betaWorkerParent = mkThread('beta-parent', 'p-b', { updatedAt: 700 });
    const betaAttention = mkThread('beta-attn', 'p-b', {
      attention: { kind: 'decision', reason: 'Pick one', at: 600 },
      lastReadAt: 100,
      updatedAt: 600,
    });
    const betaPlain = mkThread('beta-plain', 'p-b', { updatedAt: 500 });

    replaceAllThreads([
      assistantUnread,
      assistantWaiting,
      alphaUnread,
      alphaFailedUnread,
      alphaInterruptedUnread,
      betaWorkerParent,
      betaAttention,
      betaPlain,
    ]);
    setThreadStatus('asst-wait', 'pending-approval');
    setThreadStatus('alpha-failed', 'error');
    setThreadStatus('alpha-interrupted', 'interrupted');
    setBindingMock('ListThreadWorkerSummaries', async () => ({
      summaries: [{ threadId: 'beta-parent', open: 1, background: 0, needYou: 1, needYouIds: ['w-1'] }],
      next: '',
    }));
    await refreshThreadWorkerSummaries();

    // Search query must NOT filter the attention queue.
    setThreadFilterQuery('matches-nothing-at-all');

    expect(sidebarAttentionQueue().map((t) => t.id)).toEqual([
      // Tier A: Assistants first, then projects in sort order, each in sidebarListTree order
      // (beta-attn sorts above idle beta-parent because of its attention flag).
      'asst-wait',
      'beta-attn',
      'beta-parent',
      // Tier B: Assistants first, then Alpha unread; failed/interrupted/plain excluded.
      'asst-unread',
      'alpha-unread',
    ]);
  });

  it('deduplicates shared worker waits through the eligible parent while keeping standalone, grouped, owned-only, and independent waits accurate', async () => {
    __setTransportStatusForTest({ status: 'connected', nextAttemptAt: null });
    await readSidebarCatalogs();
    addProjectLocal(mkProject('p-1', 'Alpha', 0));
    addProjectLocal(mkProject('p-2', 'Beta', 1));
    upsertThreadGroup(mkGroup('g-1', 'p-1', 'Workers', 500));

    // Standalone worker in Alpha sorts ahead of its parent in Beta, and also
    // carries an older unread completion: parent still owns the single stop.
    const standaloneWorker = mkThread('w-standalone', 'p-1', {
      updatedAt: 950,
      latestTurnCompletedAt: 900,
      lastReadAt: 100,
    });
    // Grouped worker in Alpha claimed by both grandparent and parent -> 1 stop.
    const groupedWorker = mkThread('w-grouped', 'p-1', { groupId: 'g-1', updatedAt: 920 });
    const grandparent = mkThread('t-grand', 'p-1', { updatedAt: 800 });
    const parentInBeta = mkThread('t-parent', 'p-2', { updatedAt: 700 });
    // Owned-only worker (unlisted) whose parent is in Beta -> parent gets 1 stop.
    const ownedParent = mkThread('t-owned-parent', 'p-2', { updatedAt: 650 });
    // Orphan standalone worker whose parent is archived/absent -> worker itself appears.
    const orphanWorker = mkThread('w-orphan', 'p-2', { updatedAt: 600 });

    replaceAllThreads([standaloneWorker, groupedWorker, grandparent, parentInBeta, ownedParent, orphanWorker]);
    setThreadStatus('w-standalone', 'pending-approval');
    setThreadStatus('w-grouped', 'pending-approval');
    setThreadStatus('w-orphan', 'pending-approval');
    setBindingMock('ListThreadWorkerSummaries', async () => ({
      summaries: [
        { threadId: 't-grand', open: 1, background: 0, needYou: 1, needYouIds: ['w-grouped'] },
        { threadId: 't-parent', open: 2, background: 0, needYou: 2, needYouIds: ['w-standalone', 'w-grouped'] },
        { threadId: 't-owned-parent', open: 1, background: 0, needYou: 1, needYouIds: ['w-unlisted'] },
      ],
      next: '',
    }));
    await refreshThreadWorkerSummaries();

    expect(sidebarAttentionQueue().map((t) => t.id)).toEqual([
      't-grand',
      'w-orphan',
      't-parent',
      't-owned-parent',
    ]);
  });

  it('drops threads on a newly disconnected peer immediately without waiting for the 30s display grace, and restores on reconnect', async () => {
    __setTransportStatusForTest({ status: 'connected', nextAttemptAt: null });
    const peer = stageBackend({ id: 'peer-1', name: 'Peer', status: 'connected' });
    await readSidebarCatalogs();
    addProjectLocal(mkProject('p-home', 'Home', 0));
    addProjectLocal(mkProject('p-peer', 'Remote', 1));
    noteProject('p-peer', 'peer-1');

    const homeThread = mkThread('t-home', 'p-home', { updatedAt: 100 });
    const peerThread = mkThread('t-peer', 'p-peer', { updatedAt: 500 });
    noteThread('t-peer', 'peer-1');
    replaceAllThreads([homeThread, peerThread]);
    setThreadStatus('t-home', 'pending-approval');
    setThreadStatus('t-peer', 'pending-approval');

    expect(sidebarAttentionQueue().map((t) => t.id)).toEqual(['t-home', 't-peer']);

    // Newly reconnecting (well before the 30s unreachable display grace): excluded immediately.
    peer.setStatus('reconnecting');
    expect(sidebarAttentionQueue().map((t) => t.id)).toEqual(['t-home']);

    // Reconnected: back in queue immediately.
    peer.setStatus('connected');
    expect(sidebarAttentionQueue().map((t) => t.id)).toEqual(['t-home', 't-peer']);

    // Sole host disconnect (with no peers attached) excludes home threads immediately.
    resetStagedBackends();
    replaceAllThreads([homeThread]);
    __setTransportStatusForTest({ status: 'reconnecting', nextAttemptAt: null });
    expect(sidebarAttentionQueue()).toEqual([]);
  });
});
