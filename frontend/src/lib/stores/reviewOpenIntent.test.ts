import { describe, expect, it } from 'vitest';
import {
  claimPendingReviewOpen,
  consumePendingReviewOpen,
  peekPendingReviewOpen,
  releasePendingReviewOpen,
  reviewSubjectForPane,
} from './reviewOpenIntent';
import { openReviewCompanion } from './threadPaneCompanions';
import { closeCompanion, companionForSource, isCompanionOpen, openCompanion } from './companionPanes.svelte';
import { setPaneLayoutItemsForTest } from './paneLayout.svelte';
import { setReviewDiffMock } from '../../test/mocks/bindings-app';
import type { Thread } from '../types/models';

const THREAD: Thread = {
  id: 'thread-1',
  title: 'Review',
  provider: 'claude',
  projectId: 'proj-1',
  workspacePath: '/repo',
  projectPath: '/repo',
  model: 'm',
  createdAt: 0,
  updatedAt: 0,
  archived: false,
};

const WORKSPACE = { projectId: 'proj-1', workspacePath: '/repo' };

describe('reviewOpenIntent', () => {
  it('claims, peeks, consumes and supersedes pending opens per pane', () => {
    const first = claimPendingReviewOpen('pane-1', 'id-a', {
      deferInitialLoad: true,
      userInitiated: true,
    });
    expect(peekPendingReviewOpen('pane-1', 'id-a')).toEqual({
      deferInitialLoad: true,
      userInitiated: true,
    });
    expect(peekPendingReviewOpen('pane-1', 'id-other')).toBeNull();

    const second = claimPendingReviewOpen('pane-1', 'id-b', {
      deferInitialLoad: false,
      userInitiated: false,
    });
    expect(consumePendingReviewOpen('pane-1', first)).toBe(false);
    expect(peekPendingReviewOpen('pane-1', 'id-b')).toEqual({
      deferInitialLoad: false,
      userInitiated: false,
    });
    expect(consumePendingReviewOpen('pane-1', second)).toBe(true);
    expect(peekPendingReviewOpen('pane-1', 'id-b')).toBeNull();
  });

  it('releases only a matching token', () => {
    const first = claimPendingReviewOpen('pane-1', 'id-a', {
      deferInitialLoad: true,
      userInitiated: true,
    });
    const second = claimPendingReviewOpen('pane-1', 'id-b', {
      deferInitialLoad: false,
      userInitiated: true,
    });
    releasePendingReviewOpen('pane-1', first);
    expect(peekPendingReviewOpen('pane-1', 'id-b')).not.toBeNull();
    releasePendingReviewOpen('pane-1', second);
    expect(peekPendingReviewOpen('pane-1', 'id-b')).toBeNull();
  });

  it('uses distinct object tokens so a stale token can never collide across claims', () => {
    const first = claimPendingReviewOpen('pane-1', 'id-a', {
      deferInitialLoad: true,
      userInitiated: true,
    });
    expect(consumePendingReviewOpen('pane-1', first)).toBe(true);
    const second = claimPendingReviewOpen('pane-1', 'id-a', {
      deferInitialLoad: true,
      userInitiated: true,
    });
    expect(first).not.toBe(second);
    expect(consumePendingReviewOpen('pane-1', first)).toBe(false);
    expect(consumePendingReviewOpen('pane-1', second)).toBe(true);
  });

  it('opens the companion slot synchronously and bails if closed before load settles', async () => {
    setReviewDiffMock('OpenWorkspaceDiff', async () => '');
    setPaneLayoutItemsForTest([{ id: 'pane-1', paneId: 'pane-1', kind: 'thread', widthPx: 400 }]);
    const subject = reviewSubjectForPane({ threadId: 'thread-1', thread: THREAD, workspace: WORKSPACE })!;
    expect(subject).not.toBeNull();

    const opening = openReviewCompanion('pane-1', subject, { scope: 'workspace', userInitiated: true });
    // Companion slot opens synchronously before the dynamic import resolves.
    expect(isCompanionOpen('pane-1', 'review')).toBe(true);
    const companion = companionForSource('pane-1', 'review')!;
    closeCompanion(companion.paneId);
    expect(await opening).toBeNull();
  });

  it('bails if the companion slot is replaced (e.g. stashed review reopened for another thread) while loading', async () => {
    const diffMock = setReviewDiffMock('OpenWorkspaceDiff', async () => '');
    setPaneLayoutItemsForTest([{ id: 'pane-1', paneId: 'pane-1', kind: 'thread', widthPx: 400 }]);
    const subject = reviewSubjectForPane({ threadId: 'thread-1', thread: THREAD, workspace: WORKSPACE })!;

    const opening = openReviewCompanion('pane-1', subject, { scope: 'workspace', userInitiated: true });
    const firstCompanion = companionForSource('pane-1', 'review')!;
    closeCompanion(firstCompanion.paneId);
    const replacement = openCompanion('pane-1', 'review');
    expect(replacement).not.toBe(firstCompanion);

    expect(await opening).toBeNull();
    expect(diffMock).not.toHaveBeenCalled();
  });
});
