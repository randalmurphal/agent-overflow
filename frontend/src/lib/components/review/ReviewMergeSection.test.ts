import { fireEvent, waitFor, within } from '@testing-library/svelte';
import { beforeEach, describe, expect, it } from 'vitest';
import { applyPRReviewUpdated } from '../../stores/eventsPRReview';
import { applyPRThreads } from '../../stores/prReviewStore.svelte';
import { HOME_BACKEND } from '../../transport/backendKey';
import { composeWorkspaceKey } from '../../utils/workspaceKey';
import { tick } from 'svelte';
import { getToasts } from '../../stores/toast.svelte';
import { TransportError } from '../../transport/wsClient';
import { getBindingMock, setBindingMock, setReviewDiffMock } from '../../../test/mocks/bindings-app';
import { __seedGitStatusForTest } from '../../stores/gitStatusStore.svelte';
import { PR_KEY, mountReviewPanePR, prDetailFixture, resetReviewPanePR, type ReviewPaneView } from '../../../test/helpers/reviewPanePR';
import type { PRDetail } from '../../types/models';
import { flushMicrotasks } from '../../../test/helpers/threadPane';

// The Merge section through the whole pane: the store's actions, the
// pump's frames and the section's rows together, one row of the spec's
// state matrix per test (docs/specs/pull-requests.md).

function blocked(overrides: Partial<PRDetail> = {}): PRDetail {
  return prDetailFixture({
    readiness: {
      state: 'blocked',
      blockers: [
        { kind: 'approvals', text: 'Needs 1 more approval', detail: '1 of 2' },
        { kind: 'checks', text: 'Checks must pass', detail: 'unit · running', url: 'https://ci.example/run/1' },
      ],
      settled: [{ kind: 'conflicts', text: 'No conflicts with main' }],
    },
    ...overrides,
  });
}

function frame(detail: PRDetail, seq: number): void {
  applyPRReviewUpdated({ prKey: PR_KEY, detail, threads: [], events: [], headSHA: detail.headSHA, seq });
}

// Opens the section from the refs line pill, as a reader would.
async function openMergeSection(view: ReviewPaneView): Promise<void> {
  await fireEvent.click(view.getByTestId('review-pr-readiness'));
  await waitFor(() => {
    expect(view.getByTestId('review-pr-merge').getAttribute('data-open')).toBe('true');
  });
}

async function openMergeMenu(view: ReviewPaneView): Promise<HTMLElement> {
  await fireEvent.click(view.getByTestId('review-merge-trigger'));
  return await waitFor(() => view.getByTestId('review-merge-menu'));
}

beforeEach(() => {
  resetReviewPanePR();
});

describe('<ReviewMergeSection>', () => {
  it('leads the overview with the readiness, each blocker beside its fix, and the settled rows', async () => {
    const view = await mountReviewPanePR(blocked());
    const section = view.getByTestId('review-pr-merge');
    // The overview's first section, closed like the others until asked.
    expect(view.getByTestId('review-overview').firstElementChild).toBe(section);
    expect(section.getAttribute('data-open')).toBe('false');
    expect(within(section).getByTestId('review-merge-pill')).toHaveTextContent('Blocked · 2');
    // The refs line says the same thing and jumps here.
    const refsPill = view.getByTestId('review-pr-readiness');
    expect(refsPill).toHaveTextContent('Blocked · 2');
    expect(refsPill.getAttribute('data-state')).toBe('blocked');
    await fireEvent.click(refsPill);
    await waitFor(() => {
      expect(section.getAttribute('data-open')).toBe('true');
    });
    const blockers = within(section).getAllByTestId('review-merge-blocker');
    expect(blockers.map((row) => row.getAttribute('data-kind'))).toEqual(['approvals', 'checks']);
    expect(blockers[0]).toHaveTextContent('Needs 1 more approval');
    expect(blockers[0]).toHaveTextContent('1 of 2');
    expect(within(blockers[0]).getByTestId('review-merge-row-approve')).toHaveTextContent('Approve');
    expect(within(blockers[1]).getByTestId('review-merge-row-pipeline')).toHaveTextContent('Open pipeline');
    const settled = within(section).getAllByTestId('review-merge-settled');
    expect(settled).toHaveLength(1);
    expect(settled[0]).toHaveTextContent('No conflicts with main');
    // Blocked, the button's first action is auto-merge and "Merge now"
    // names what it waits for.
    expect(view.getByTestId('review-merge-trigger')).toHaveTextContent('Auto-merge when ready');
    const menu = await openMergeMenu(view);
    const now = within(menu).getByTestId('review-merge-now');
    expect(now.getAttribute('aria-disabled')).toBe('true');
    expect(now).toHaveTextContent('Needs 1 more approval · Checks must pass');
    expect(within(menu).getByTestId('review-merge-auto').getAttribute('aria-disabled')).toBeNull();
  });

  it('approves with the head the pane holds, stays pending until the frame lands, then offers Unapprove', async () => {
    const approve = setBindingMock('ApprovePR', async () => ({ seq: 2 }));
    const view = await mountReviewPanePR(blocked());
    await openMergeSection(view);
    const button = view.getByTestId('review-merge-approve');
    expect(button).toHaveTextContent('Approve');
    await fireEvent.click(button);
    expect(approve).toHaveBeenCalledWith(expect.objectContaining({ Number: 5 }), 'sha-a');
    // The forge accepted; the pump has not answered yet: still pending.
    await waitFor(() => {
      expect(approve).toHaveBeenCalledTimes(1);
    });
    expect(view.getByTestId('review-merge-approve')).toBeDisabled();
    expect(view.getByTestId('review-merge-trigger')).toBeDisabled();
    const approved = blocked({
      merge: { ...blocked().merge, viewerApproved: true },
      readiness: { state: 'blocked', blockers: [{ kind: 'checks', text: 'Checks must pass' }], settled: [{ kind: 'approvals', text: 'Approved by you' }] },
    });
    frame(approved, 2);
    await waitFor(() => {
      expect(view.getByTestId('review-merge-approve')).toHaveTextContent('Unapprove');
    });
    expect(view.getByTestId('review-merge-approve')).toBeEnabled();
    expect(view.getByTestId('review-merge-pill')).toHaveTextContent('Blocked · 1');
    expect(view.getByTestId('review-merge-you-approved')).toBeInTheDocument();
    const unapprove = setBindingMock('UnapprovePR', async () => ({ seq: 3 }));
    await fireEvent.click(view.getByTestId('review-merge-approve'));
    await waitFor(() => {
      expect(unapprove).toHaveBeenCalledTimes(1);
    });
  });

  it('shows a refused action as one sentence with details and re-reads the PR', async () => {
    setBindingMock('ApprovePR', async () => {
      throw new TransportError('forge_refused', 'You cannot approve your own pull request.', { detail: { ref: 'abc', method: 'ApprovePR', at: 1, chain: ['You cannot approve your own pull request.', 'forge POST: HTTP 422'] } });
    });
    const view = await mountReviewPanePR(blocked());
    await fireEvent.click(view.getByTestId('review-merge-approve'));
    await waitFor(() => {
      expect(getToasts().at(-1)?.message).toBe('Approve failed: You cannot approve your own pull request.');
    });
    expect(getToasts().at(-1)?.captured).toBeDefined();
    expect(getToasts().at(-1)?.action).toBeUndefined();
    expect(view.getByTestId('review-merge-approve')).toBeEnabled();
    await waitFor(() => {
      expect(getBindingMock('GetPRDetail')).toHaveBeenCalled();
    });
  });

  it('merges with the method and toggles the menu shows, then follows the frame to merged', async () => {
    const merge = setBindingMock('MergePR', async () => ({ seq: 2, outcome: { merged: true, autoMerge: false, sha: 'm1' } }));
    const view = await mountReviewPanePR(prDetailFixture());
    await openMergeSection(view);
    const trigger = view.getByTestId('review-merge-trigger');
    expect(trigger).toHaveTextContent('Merge');
    expect(view.getByTestId('review-pr-readiness')).toHaveTextContent('Ready to merge');
    let menu = await openMergeMenu(view);
    // The project's methods, its default checked; a pick keeps the menu.
    expect(within(menu).getByTestId('review-merge-method-merge')).toHaveTextContent('project default');
    expect(within(menu).getByTestId('review-merge-method-merge')).toHaveTextContent('✓');
    await fireEvent.click(within(menu).getByTestId('review-merge-method-squash'));
    expect(within(menu).getByTestId('review-merge-method-squash')).toHaveTextContent('✓');
    expect(within(menu).getByTestId('review-merge-delete-branch').getAttribute('aria-checked')).toBe('false');
    await fireEvent.click(within(menu).getByTestId('review-merge-delete-branch'));
    expect(within(menu).getByTestId('review-merge-delete-branch').getAttribute('aria-checked')).toBe('true');
    expect(within(menu).getByTestId('review-merge-auto')).toHaveTextContent('already ready');
    await fireEvent.click(within(menu).getByTestId('review-merge-now'));
    expect(merge).toHaveBeenCalledWith(expect.objectContaining({ Number: 5 }), { method: 'squash', headSHA: 'sha-a', deleteBranch: true, autoMerge: false });
    await waitFor(() => {
      expect(view.queryByTestId('review-merge-menu')).toBeNull();
    });
    expect(trigger).toBeDisabled();
    frame(prDetailFixture({
      state: 'merged',
      mergedAt: '2026-10-20T10:00:00Z',
      mergedBy: 'octocat',
      readiness: { state: 'merged', blockers: [], settled: [] },
      merge: { ...prDetailFixture().merge, viewerCanMerge: false, viewerCanApprove: false },
    }), 2);
    await waitFor(() => {
      expect(view.getByTestId('review-merge-pill')).toHaveTextContent('Merged');
    });
    expect(view.queryByTestId('review-merge-trigger')).toBeNull();
    expect(view.queryByTestId('review-merge-approve')).toBeNull();
    const row = view.getByTestId('review-merge-settled');
    expect(row.getAttribute('data-kind')).toBe('merged');
    expect(row).toHaveTextContent('Merged by octocat');
    menu = view.queryByTestId('review-merge-menu') as HTMLElement;
    expect(menu).toBeNull();
  });

  it('offers Reload when the head moved under the merge', async () => {
    setBindingMock('MergePR', async () => {
      throw new TransportError('forge_stale_head', 'The branch moved after you loaded this PR. Reload and try again.');
    });
    const view = await mountReviewPanePR(prDetailFixture());
    const menu = await openMergeMenu(view);
    await fireEvent.click(within(menu).getByTestId('review-merge-now'));
    await waitFor(() => {
      expect(getToasts().at(-1)?.message).toBe('Merge failed: The branch moved after you loaded this PR. Reload and try again.');
    });
    expect(getToasts().at(-1)?.action?.label).toBe('Reload');
    expect(view.getByTestId('review-merge-trigger')).toBeEnabled();
    // Pressing it is a person's reload, which may ask for git credentials.
    const diff = getBindingMock('OpenPRDiff')!;
    const calls = diff.mock.calls.length;
    getToasts().at(-1)!.action!.run();
    await waitFor(() => expect(diff.mock.calls.length).toBe(calls + 1));
    expect(diff.mock.calls.at(-1)?.at(-1)).toBe(true);
  });

  it('arms auto-merge from a blocked PR and shows the armed request with its cancel', async () => {
    const merge = setBindingMock('MergePR', async () => ({ seq: 2, outcome: { merged: false, autoMerge: true } }));
    const view = await mountReviewPanePR(blocked());
    await openMergeSection(view);
    const menu = await openMergeMenu(view);
    await fireEvent.click(within(menu).getByTestId('review-merge-auto'));
    expect(merge).toHaveBeenCalledWith(expect.objectContaining({ Number: 5 }), { method: 'merge', headSHA: 'sha-a', deleteBranch: false, autoMerge: true });
    frame(blocked({
      merge: {
        ...blocked().merge,
        autoMerge: { method: 'squash', byLogin: 'octocat', byName: 'Octo Cat', at: '2026-10-20T10:00:00Z', waitsFor: 'the checks pass', canCancel: true },
      },
    }), 2);
    await waitFor(() => {
      expect(view.getByTestId('review-merge-trigger')).toHaveTextContent('Auto-merge set');
    });
    const armed = view.getByTestId('review-merge-armed');
    expect(armed).toHaveTextContent('Auto-merge set by Octo Cat · Squash and merge');
    expect(armed).toHaveTextContent('Merges once the checks pass');
    const cancel = setBindingMock('CancelPRAutoMerge', async () => ({ seq: 3 }));
    await fireEvent.click(within(armed).getByTestId('review-merge-row-cancel-auto'));
    await waitFor(() => {
      expect(cancel).toHaveBeenCalledTimes(1);
    });
    // Pending until the pump answers; the forge still reports it armed.
    expect(view.getByTestId('review-merge-trigger')).toBeDisabled();
    frame(blocked({
      merge: {
        ...blocked().merge,
        autoMerge: { method: 'squash', byLogin: 'octocat', byName: 'Octo Cat', at: '2026-10-20T10:00:00Z', waitsFor: 'the checks pass', canCancel: true },
      },
    }), 3);
    await waitFor(() => {
      expect(view.getByTestId('review-merge-trigger')).toBeEnabled();
    });
    const reopened = await openMergeMenu(view);
    expect(within(reopened).getByTestId('review-merge-cancel-auto')).toBeInTheDocument();
    expect(within(reopened).queryByTestId('review-merge-auto')).toBeNull();
  });

  it('adds to a required merge queue, shows the place it holds and removes it', async () => {
    const queue = { required: true, queued: false, canRemove: false };
    const ready = prDetailFixture({ merge: { ...prDetailFixture().merge, deleteBranchOffered: false, queue } });
    const merge = setBindingMock('MergePR', async () => ({ seq: 2, outcome: { merged: false, autoMerge: true } }));
    const view = await mountReviewPanePR(ready);
    await openMergeSection(view);
    // Merge now adds the PR to the queue, and the labels say so; the
    // queue writes its own commit message.
    expect(view.getByTestId('review-merge-trigger')).toHaveTextContent('Add to merge queue');
    const menu = await openMergeMenu(view);
    expect(within(menu).getByTestId('review-merge-now')).toHaveTextContent('Add to merge queue');
    expect(within(menu).getByTestId('review-merge-auto')).toHaveTextContent('Add to merge queue when ready');
    expect(within(menu).queryByTestId('review-merge-edit-message')).toBeNull();
    expect(within(menu).queryByTestId('review-merge-delete-branch')).toBeNull();
    await fireEvent.click(within(menu).getByTestId('review-merge-now'));
    expect(merge).toHaveBeenCalledWith(expect.objectContaining({ Number: 5 }), { method: 'merge', headSHA: 'sha-a', deleteBranch: false, autoMerge: false });
    const autoMerge = { method: 'merge', byLogin: 'octocat', byName: 'Octo Cat', at: '2026-10-20T10:00:00Z', waitsFor: 'all merge checks pass', canCancel: true };
    frame(prDetailFixture({ merge: { ...ready.merge, autoMerge, queue: { required: true, queued: true, position: 2, size: 3, canRemove: true } } }), 2);
    await waitFor(() => {
      expect(view.getByTestId('review-merge-trigger')).toHaveTextContent('In merge queue');
    });
    expect(getToasts().some((toast) => toast.message === 'Merging…')).toBe(false);
    const armed = view.getByTestId('review-merge-armed');
    expect(armed).toHaveTextContent('In the merge queue · 2 of 3');
    expect(armed).toHaveTextContent('Added by Octo Cat · Merge commit');
    const reopened = await openMergeMenu(view);
    expect(within(reopened).getByTestId('review-merge-cancel-auto')).toHaveTextContent('Remove from merge queue');
    await fireEvent.click(view.getByTestId('review-merge-trigger'));
    const cancel = setBindingMock('CancelPRAutoMerge', async () => ({ seq: 3 }));
    const remove = within(armed).getByTestId('review-merge-row-cancel-auto');
    expect(remove).toHaveTextContent('Remove');
    await fireEvent.click(remove);
    await waitFor(() => {
      expect(cancel).toHaveBeenCalledTimes(1);
    });
    // Waiting to join: the armed row says what it waits for.
    frame(prDetailFixture({ merge: { ...ready.merge, autoMerge, queue: { required: true, queued: false, canRemove: true } } }), 3);
    await waitFor(() => {
      expect(view.getByTestId('review-merge-armed')).toHaveTextContent('Joins the merge queue once all checks pass');
    });
    expect(view.getByTestId('review-merge-armed')).not.toHaveTextContent('Merges once');
    expect(view.getByTestId('review-merge-trigger')).toHaveTextContent('Auto-merge set');
  });

  it('hides the actions a viewer cannot take and says why', async () => {
    const view = await mountReviewPanePR(blocked({
      merge: {
        ...blocked().merge,
        viewerCanMerge: false,
        viewerCanApprove: false,
        cannotMergeReason: 'You do not have write access to owner/repo.',
        cannotApproveReason: 'You cannot approve your own pull request.',
      },
    }));
    expect(view.queryByTestId('review-merge-trigger')).toBeNull();
    expect(view.queryByTestId('review-merge-approve')).toBeNull();
    await fireEvent.click(view.getByTestId('review-pr-readiness'));
    await waitFor(() => {
      expect(view.getByTestId('review-merge-cannot')).toHaveTextContent('You do not have write access to owner/repo.');
    });
    // The approvals blocker row carries no Approve; it says why instead.
    const approvals = view.getAllByTestId('review-merge-blocker')[0];
    expect(within(approvals).queryByTestId('review-merge-row-approve')).toBeNull();
    expect(within(approvals).getByTestId('review-merge-cannot-approve')).toHaveTextContent('You cannot approve your own pull request.');
  });

  it('offers the fixes of the rebase and draft blockers', async () => {
    const update = setBindingMock('UpdatePRBranch', async () => ({ seq: 3 }));
    const ready = setBindingMock('MarkPRReady', async () => ({ seq: 2 }));
    const view = await mountReviewPanePR(blocked({
      readiness: { state: 'draft', blockers: [{ kind: 'draft', text: 'Still a draft' }, { kind: 'rebase', text: 'Behind main' }], settled: [] },
    }));
    expect(view.getByTestId('review-pr-readiness')).toHaveTextContent('Draft');
    await fireEvent.click(view.getByTestId('review-pr-readiness'));
    const rows = await waitFor(() => view.getAllByTestId('review-merge-blocker'));
    await fireEvent.click(within(rows[0]).getByTestId('review-merge-row-ready'));
    await waitFor(() => {
      expect(ready).toHaveBeenCalledTimes(1);
    });
    // One action at a time: the second fix waits for the first's frame.
    expect(within(rows[1]).getByTestId('review-merge-row-rebase')).toBeDisabled();
    frame(blocked({ readiness: { state: 'blocked', blockers: [{ kind: 'rebase', text: 'Behind main' }], settled: [] } }), 2);
    await waitFor(() => {
      expect(view.getAllByTestId('review-merge-blocker')).toHaveLength(1);
    });
    await fireEvent.click(within(view.getAllByTestId('review-merge-blocker')[0]).getByTestId('review-merge-row-rebase'));
    await waitFor(() => {
      expect(update).toHaveBeenCalledWith(expect.objectContaining({ Number: 5 }), 'sha-a');
    });
  });

  it('says why the rebase, draft and approval fixes the forge refuses this viewer are missing', async () => {
    const view = await mountReviewPanePR(blocked({
      readiness: { state: 'draft', blockers: [{ kind: 'draft', text: 'Still a draft' }, { kind: 'rebase', text: 'Behind main' }], settled: [{ kind: 'approvals', text: 'Approved by you' }] },
      merge: {
        ...blocked().merge,
        viewerApproved: true,
        viewerCanUpdateBranch: false,
        cannotUpdateBranchReason: "The author's fork does not allow edits from maintainers, so only the author can update this branch.",
        viewerCanMarkReady: false,
        cannotMarkReadyReason: 'Only the author and people with write access can mark this pull request ready for review.',
        viewerCanUnapprove: false,
        cannotUnapproveReason: 'Withdrawing an approval dismisses it, which needs write access to this repository.',
      },
    }));
    // Merging is still offered: the controls are each their own.
    expect(view.getByTestId('review-merge-trigger')).toBeInTheDocument();
    expect(view.queryByTestId('review-merge-approve')).toBeNull();
    await openMergeSection(view);
    const [draft, rebase] = view.getAllByTestId('review-merge-blocker');
    expect(within(draft).queryByTestId('review-merge-row-ready')).toBeNull();
    expect(within(draft).getByTestId('review-merge-cannot-ready')).toHaveTextContent('Only the author and people with write access');
    expect(within(rebase).queryByTestId('review-merge-row-rebase')).toBeNull();
    expect(within(rebase).getByTestId('review-merge-cannot-update')).toHaveTextContent("The author's fork does not allow edits from maintainers");
    expect(view.getByTestId('review-merge-cannot-unapprove')).toHaveTextContent('Withdrawing an approval dismisses it');
  });

  it('lists forge events in the conversation and counts them, without repeating a verdict', async () => {
    const detail = prDetailFixture({
      latestReviews: [{ authorLogin: 'alice', authorName: 'Alice', state: 'APPROVED', submittedAt: '2026-10-20T09:00:00Z', body: '', commitSHA: 'sha-a' }],
    });
    const view = await mountReviewPanePR(detail, {
      events: [
        { id: 'e1', kind: 'approved', actorLogin: 'alice', actorName: 'Alice', at: '2026-10-20T09:00:10Z' },
        { id: 'e2', kind: 'marked_ready', actorLogin: 'octocat', at: '2026-10-20T08:00:00Z', text: 'marked this pull request as ready for review' },
        { id: 'e3', kind: 'force_pushed', actorLogin: 'octocat', at: '2026-10-20T07:00:00Z', ref: 'abcdef1234567' },
      ],
    });
    const conversation = view.getByTestId('review-pr-conversation');
    expect(within(conversation).getByText('3')).toBeInTheDocument();
    await fireEvent.click(conversation.querySelector('button')!);
    const rows = await waitFor(() => view.getAllByTestId('review-conversation-event'));
    expect(rows.map((row) => row.getAttribute('data-kind'))).toEqual(['marked_ready', 'force_pushed']);
    expect(rows[0]).toHaveTextContent('octocat');
    expect(rows[0]).toHaveTextContent('marked as ready');
    expect(rows[1]).toHaveTextContent('force-pushed');
    expect(within(rows[1]).getByText('abcdef1', { selector: '.font-mono' })).toBeInTheDocument();
    expect(view.getAllByTestId('review-conversation-verdict')).toHaveLength(1);
  });

  it('labels a dismissed verdict as review dismissed', async () => {
    const detail = prDetailFixture({
      latestReviews: [{ authorLogin: 'alice', authorName: 'Alice', state: 'DISMISSED', submittedAt: '2026-10-20T09:00:00Z', body: 'Looked fine before the rewrite.', commitSHA: 'sha-a' }],
    });
    const view = await mountReviewPanePR(detail);
    const conversation = view.getByTestId('review-pr-conversation');
    await fireEvent.click(conversation.querySelector('button')!);
    const row = await waitFor(() => view.getByTestId('review-conversation-verdict'));
    expect(within(row).getAllByText('review dismissed')).toHaveLength(2);
    expect(row).toHaveTextContent('Looked fine before the rewrite.');
  });

  it('shows a forbidden pump failure in the login banner', async () => {
    const view = await mountReviewPanePR(prDetailFixture());
    applyPRReviewUpdated({ prKey: PR_KEY, error: 'Your github.com token lacks the `repo` scope, so the app cannot read owner/repo#5.', errorKind: 'forbidden', seq: 2 });
    await waitFor(() => {
      expect(view.getByTestId('review-pr-setup')).toHaveTextContent('lacks the `repo` scope');
    });
    expect(view.queryByTestId('review-pr-update-error')).toBeNull();
  });
});

describe('<ReviewMergeSection> guards', () => {
  it('withholds every action while the diff is stale or the pump is failing, and pins the head the diff was loaded at', async () => {
    const approve = setBindingMock('ApprovePR', async () => ({ seq: 5 }));
    const view = await mountReviewPanePR(blocked());
    await openMergeSection(view);
    // A push the reader has not seen: the banner, and no action until Reload.
    frame(blocked({ headSHA: 'sha-b' }), 2);
    await waitFor(() => {
      expect(view.getByTestId('review-pr-stale')).toBeInTheDocument();
    });
    expect(view.getByTestId('review-merge-approve')).toBeDisabled();
    expect(view.getByTestId('review-merge-trigger')).toBeDisabled();
    expect(view.getByTestId('review-merge-trigger').getAttribute('title')).toContain('Reload to act on it');
    await fireEvent.click(view.getByTestId('review-merge-approve'));
    expect(approve).not.toHaveBeenCalled();
    // Back on the loaded head: the action sends that head, never a newer one.
    frame(blocked({ headSHA: 'sha-a' }), 3);
    await waitFor(() => {
      expect(view.getByTestId('review-merge-approve')).toBeEnabled();
    });
    applyPRReviewUpdated({ prKey: PR_KEY, error: 'failed to refresh pull request (id: x)', errorKind: 'transient', seq: 4 });
    await waitFor(() => {
      expect(view.getByTestId('review-merge-approve')).toBeDisabled();
    });
    frame(blocked({ headSHA: 'sha-a' }), 5);
    await waitFor(() => {
      expect(view.getByTestId('review-merge-approve')).toBeEnabled();
    });
    await fireEvent.click(view.getByTestId('review-merge-approve'));
    expect(approve).toHaveBeenCalledWith(expect.objectContaining({ Number: 5 }), 'sha-a');
  });

  it('does not stay pending when the frame lands before the call answers', async () => {
    const approved = blocked({ merge: { ...blocked().merge, viewerApproved: true } });
    setBindingMock('ApprovePR', async () => {
      frame(approved, 2);
      return { seq: 2 };
    });
    const view = await mountReviewPanePR(blocked());
    await openMergeSection(view);
    await fireEvent.click(view.getByTestId('review-merge-approve'));
    await waitFor(() => {
      expect(view.getByTestId('review-merge-approve')).toHaveTextContent('Unapprove');
    });
    expect(view.getByTestId('review-merge-approve')).toBeEnabled();
    expect(view.getByTestId('review-merge-trigger')).toBeEnabled();
  });

  it('settles at once when the poll found nothing changed, and stays pending through a comments-only refresh', async () => {
    // The pump polled and stamped nothing: its seq is the one already
    // applied, so the old label is the forge's answer.
    setBindingMock('ApprovePR', async () => ({ seq: 1 }));
    const view = await mountReviewPanePR(blocked());
    await openMergeSection(view);
    await fireEvent.click(view.getByTestId('review-merge-approve'));
    await waitFor(() => {
      expect(getBindingMock('ApprovePR')).toHaveBeenCalledTimes(1);
    });
    expect(view.getByTestId('review-merge-approve')).toBeEnabled();
    expect(view.getByTestId('review-merge-approve')).toHaveTextContent('Approve');

    // A later action whose poll stamped seq 2: a thread refresh replaces
    // the snapshot without a frame, so the action is still pending; the
    // frame settles it.
    setBindingMock('ApprovePR', async () => ({ seq: 2 }));
    await fireEvent.click(view.getByTestId('review-merge-approve'));
    await waitFor(() => {
      expect(view.getByTestId('review-merge-approve')).toBeDisabled();
    });
    applyPRThreads(composeWorkspaceKey(HOME_BACKEND, PR_KEY), []);
    await tick();
    expect(view.getByTestId('review-merge-approve')).toBeDisabled();
    expect(view.getByTestId('review-merge-trigger')).toBeDisabled();
    frame(blocked({ merge: { ...blocked().merge, viewerApproved: true } }), 2);
    await waitFor(() => {
      expect(view.getByTestId('review-merge-approve')).toHaveTextContent('Unapprove');
    });
    expect(view.getByTestId('review-merge-approve')).toBeEnabled();
  });

  it('sends no branch delete with a GitHub auto-merge and says so', async () => {
    const merge = setBindingMock('MergePR', async () => ({ seq: 2, outcome: { merged: false, autoMerge: true } }));
    const view = await mountReviewPanePR(blocked());
    await openMergeSection(view);
    let menu = await openMergeMenu(view);
    await fireEvent.click(within(menu).getByTestId('review-merge-delete-branch'));
    expect(within(menu).getByTestId('review-merge-auto')).toHaveTextContent('GitHub keeps the branch');
    await fireEvent.click(within(menu).getByTestId('review-merge-auto'));
    expect(merge).toHaveBeenCalledWith(expect.objectContaining({ Number: 5 }), { method: 'merge', headSHA: 'sha-a', deleteBranch: false, autoMerge: true });
    menu = view.queryByTestId('review-merge-menu') as HTMLElement;
    expect(menu).toBeNull();
  });

  it('keeps the merged PR on screen after git status stops listing it', async () => {
    const view = await mountReviewPanePR(prDetailFixture());
    frame(prDetailFixture({ state: 'merged', mergedBy: 'octocat', readiness: { state: 'merged', blockers: [], settled: [] } }), 2);
    await waitFor(() => {
      expect(view.getByTestId('review-pr-readiness')).toHaveTextContent('Merged');
    });
    __seedGitStatusForTest('/repo', {
      isRepo: true,
      branch: 'feature',
      isDefaultBranch: false,
      hasChanges: false,
      insertions: 0,
      deletions: 0,
      fileCount: 0,
      hasUpstream: true,
      aheadCount: 0,
      behindCount: 0,
      hasOriginRemote: true,
      forge: 'github',
      openPrUrl: '',
      openPrNumber: 0,
    });
    await flushMicrotasks();
    expect(view.getByTestId('review-pr-readiness')).toHaveTextContent('Merged');
    expect(view.getByTestId('review-pr-merge')).toBeInTheDocument();
  });

  it('keeps the overview when the filter hides every file or the diff is empty', async () => {
    setReviewDiffMock('OpenPRDiff', async () => [
      'diff --git a/src/app.test.ts b/src/app.test.ts',
      'index 1111111..2222222 100644',
      '--- a/src/app.test.ts',
      '+++ b/src/app.test.ts',
      '@@ -1 +1 @@',
      '-old',
      '+new',
    ].join('\n'));
    const view = await mountReviewPanePR(blocked());
    await fireEvent.click(view.getByTestId('review-tree-ext-trigger'));
    // The filter narrows the diff by default.
    await fireEvent.click(await waitFor(() => view.getByTestId('review-tree-hide-tests')));
    await waitFor(() => {
      expect(view.getByTestId('review-filter-empty')).toBeInTheDocument();
    });
    expect(view.getByTestId('review-overview')).toBeInTheDocument();
    expect(view.getByTestId('review-pr-merge')).toBeInTheDocument();
    expect(view.getByTestId('review-tree-ext-trigger')).toBeInTheDocument();

    view.unmount();
    resetReviewPanePR();
    setReviewDiffMock('OpenPRDiff', async () => '');
    const empty = await mountReviewPanePR(blocked());
    expect(empty.getByTestId('review-empty')).toBeInTheDocument();
    expect(empty.getByTestId('review-overview')).toBeInTheDocument();
    expect(empty.getByTestId('review-pr-merge')).toBeInTheDocument();
    expect(empty.queryByTestId('review-tree-ext-trigger')).toBeNull();
  });

  describe('on a GitHub base with a merge queue', () => {
    // GitHub's queue sets the method itself: the options carry none.
    function queueBase(base: PRDetail, queue: NonNullable<PRDetail['merge']['queue']> = { required: true, queued: false, canRemove: false }): PRDetail {
      return { ...base, merge: { ...base.merge, methods: [], deleteBranchOffered: false, queue } };
    }

    it('adds the PR to the queue with no method, then shows its place and removes it', async () => {
      const merge = setBindingMock('MergePR', async () => ({ seq: 2, outcome: { merged: false, autoMerge: true } }));
      const view = await mountReviewPanePR(queueBase(prDetailFixture()));
      await openMergeSection(view);
      expect(view.getByTestId('review-merge-trigger')).toHaveTextContent('Add to merge queue');
      let menu = await openMergeMenu(view);
      expect(within(menu).queryByTestId('review-merge-method-merge')).toBeNull();
      expect(within(menu).queryByTestId('review-merge-delete-branch')).toBeNull();
      expect(within(menu).getByTestId('review-merge-auto')).toHaveTextContent('Add to merge queue when ready');
      await fireEvent.click(within(menu).getByTestId('review-merge-now'));
      expect(merge).toHaveBeenCalledWith(expect.objectContaining({ Number: 5 }), { method: '', headSHA: 'sha-a', deleteBranch: false, autoMerge: false });
      await waitFor(() => {
        expect(view.getByTestId('review-merge-trigger')).toBeDisabled();
      });
      expect(getToasts().some((toast) => toast.message === 'Merging…')).toBe(false);
      // Queued at once: GitHub's entry stands as the armed request, no method.
      frame(queueBase({ ...prDetailFixture(), merge: { ...prDetailFixture().merge, autoMerge: { method: '', byLogin: 'octocat', byName: 'Octo Cat', at: '2026-10-20T10:00:00Z', waitsFor: '', canCancel: true } } },
        { required: true, queued: true, position: 2, size: 3, canRemove: true }), 2);
      await waitFor(() => {
        expect(view.getByTestId('review-merge-trigger')).toHaveTextContent('In merge queue');
      });
      const armed = view.getByTestId('review-merge-armed');
      expect(armed.getAttribute('data-queued')).toBe('true');
      expect(armed).toHaveTextContent('In the merge queue · 2 of 3');
      expect(armed).toHaveTextContent('Added by Octo Cat');
      expect(armed).not.toHaveTextContent('Added by Octo Cat · Merge');
      menu = await openMergeMenu(view);
      expect(within(menu).getByTestId('review-merge-cancel-auto')).toHaveTextContent('Remove from merge queue');
      const cancel = setBindingMock('CancelPRAutoMerge', async () => ({ seq: 3 }));
      await fireEvent.click(within(menu).getByTestId('review-merge-cancel-auto'));
      await waitFor(() => {
        expect(cancel).toHaveBeenCalledWith(expect.objectContaining({ Number: 5 }));
      });
    });

    it('adds a blocked PR when ready, with no method', async () => {
      const merge = setBindingMock('MergePR', async () => ({ seq: 2, outcome: { merged: false, autoMerge: true } }));
      const view = await mountReviewPanePR(queueBase(blocked()));
      await openMergeSection(view);
      expect(view.getByTestId('review-merge-trigger')).toHaveTextContent('Add to merge queue when ready');
      const menu = await openMergeMenu(view);
      await fireEvent.click(within(menu).getByTestId('review-merge-auto'));
      expect(merge).toHaveBeenCalledWith(expect.objectContaining({ Number: 5 }), { method: '', headSHA: 'sha-a', deleteBranch: false, autoMerge: true });
    });
  });
});
