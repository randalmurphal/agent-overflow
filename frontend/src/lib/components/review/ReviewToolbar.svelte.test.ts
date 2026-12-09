import { afterEach, describe, expect, it, vi } from 'vitest';
import { flushSync, mount as mountComponent, unmount } from 'svelte';
import ReviewToolbar from './ReviewToolbar.svelte';
import type { ReviewPaneState } from '../../stores/reviewPane.svelte';
import type { GitStatus, WorkspaceRef } from '../../types/git';

class FakeReview {
  loading = $state(false);
  conflictView = null;
  ciLogView = null;
  scope = 'workspace';
  pinned = false;
  prRef = null;
  baseBranch = 'main';
  selectedEditKey = null;
  edits = [];
  editTurnLabels = new Map();
  commits = [];
  commitsTotal = 0;
  selectedCommits = null;
  hideResolved = false;
  ignoreWhitespace = false;
  canIgnoreWhitespace = true;
  viewMode = 'unified';
  wordWrap = false;
  allCollapsed = false;
  reload = vi.fn(async () => {});
}

function status(fileCount: number): GitStatus {
  return { isRepo: true, branch: 'main', fileCount, insertions: fileCount, deletions: 0, aheadCount: 0, behindCount: 0 } as GitStatus;
}

const workspace = { kind: 'root', projectId: 'p', path: '/repo' } as unknown as WorkspaceRef;

let mounted: Record<string, unknown> | null = null;
afterEach(() => {
  if (mounted) unmount(mounted);
  mounted = null;
});

function mount(gitStatus: GitStatus | null, loading = false) {
  const review = new FakeReview();
  review.loading = loading;
  // Only the prop a step changes changes, as in ReviewPane, whose review is constant.
  const props = $state({
    workspace, threadId: null, branches: [], stats: { files: 0, additions: 0, deletions: 0 }, collapsibleFileCount: 0,
    review: review as unknown as ReviewPaneState, gitStatus,
  });
  const target = document.body.appendChild(document.createElement('div'));
  mounted = mountComponent(ReviewToolbar, { target, props });
  flushSync();
  return {
    review,
    stale: () => target.querySelector('[data-testid="review-reload"]')?.getAttribute('data-stale') === 'true',
    setStatus: (next: GitStatus | null) => { props.gitStatus = next; flushSync(); },
    setLoading: (next: boolean) => { review.loading = next; flushSync(); },
  };
}

describe('ReviewToolbar stale dot', () => {
  it('flags a working tree that moved after the diff loaded, until a load completes against it', () => {
    const toolbar = mount(status(1));
    expect(toolbar.stale()).toBe(false);

    toolbar.setStatus(status(2));
    expect(toolbar.stale()).toBe(true);

    toolbar.setLoading(true);
    expect(toolbar.stale()).toBe(false);
    toolbar.setStatus(status(3));
    toolbar.setLoading(false);
    expect(toolbar.stale()).toBe(false);

    toolbar.setStatus(status(4));
    expect(toolbar.stale()).toBe(true);
  });

  it('adopts the first status as the baseline when the diff loaded before it', () => {
    const toolbar = mount(null, true);
    toolbar.setLoading(false);
    toolbar.setStatus(null);
    toolbar.setStatus(status(1));
    expect(toolbar.stale()).toBe(false);

    toolbar.setStatus(status(2));
    expect(toolbar.stale()).toBe(true);
  });
});
