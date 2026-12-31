// Unit tests for readSidebarGroupJumpSnapshot: verifies visible-group
// ordering, empty-group skipping, the 9-target cap, search filtering, folded
// project focused-group preservation, and hidden Projects section behavior.

import { describe, expect, it } from 'vitest';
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
import { applySettingsSnapshot } from '../../stores/settings.svelte';
import { setThreadStatus } from '../../stores/threadStatuses.svelte';
import { refreshThreadWorkerSummaries } from '../../stores/threadWorkerSummaries.svelte';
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
  it('orders Tier A (waiting on you & blocked workers) before Tier B (unread), Assistants first, ignores search, and excludes failed/interrupted', async () => {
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
});
