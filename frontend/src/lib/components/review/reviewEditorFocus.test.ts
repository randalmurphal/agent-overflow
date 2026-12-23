import { fireEvent, render, waitFor, within } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import ReviewCommentEditorShell from './ReviewCommentEditorShell.svelte';
import ReviewReactionPicker from './ReviewReactionPicker.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { mountReviewPanePR, prDetailFixture, resetReviewPanePR, type ReviewPaneView } from '../../../test/helpers/reviewPanePR';
import type { ReviewReactions } from '../../stores/reviewReactions.svelte';
import type { PRDetail, PRManageCan, ReviewComment, ReviewThread } from '../../types/models';

// Where focus goes as the PR editors and pickers open and close: an
// opened editor or picker takes focus, an editor closed with focus in it
// hands focus back to the control that opened it, and a refused Bypass
// takes back the focus its pending write dropped.

const CAN: PRManageCan = {
  editTitle: true,
  editDescription: true,
  reviewers: true,
  assignees: false,
  labels: false,
  close: false,
  reopen: false,
  convertToDraft: false,
  markReady: false,
  rerequest: false,
  dismiss: true,
  bypass: false,
  reviewerTeams: false,
};

function detail(overrides: Partial<PRDetail> = {}): PRDetail {
  return prDetailFixture({
    title: 'The title',
    body: 'The body.',
    manage: { reviewers: [{ login: 'kchen', name: 'Kim Chen', state: 'CHANGES_REQUESTED' }], assignees: [], labels: [], can: CAN },
    ...overrides,
  });
}

function active(): Element | null {
  return document.activeElement;
}

beforeEach(() => {
  resetReviewPanePR();
});

describe('the title editor', () => {
  it('takes focus with the title selected, and gives it back to Edit on Escape', async () => {
    const view = await mountReviewPanePR(detail());
    await fireEvent.click(view.getByTestId('review-title-edit'));
    const input = await waitFor(() => view.getByTestId('review-title-input') as HTMLInputElement);
    expect(active()).toBe(input);
    expect([input.selectionStart, input.selectionEnd]).toEqual([0, 'The title'.length]);
    await fireEvent.keyDown(input, { key: 'Escape' });
    await waitFor(() => expect(view.queryByTestId('review-title-input')).toBeNull());
    await waitFor(() => expect(active()).toBe(view.getByTestId('review-title-edit')));
  });

  it('leaves focus the reader moved elsewhere when it closes', async () => {
    const view = await mountReviewPanePR(detail());
    await fireEvent.click(view.getByTestId('review-title-edit'));
    await waitFor(() => expect(active()).toBe(view.getByTestId('review-title-input')));
    const elsewhere = view.getByTestId('review-description-edit');
    elsewhere.focus();
    await fireEvent.keyDown(view.getByTestId('review-title-input'), { key: 'Escape' });
    await waitFor(() => expect(view.queryByTestId('review-title-input')).toBeNull());
    await new Promise((done) => setTimeout(done, 0));
    expect(active()).toBe(elsewhere);
  });
});

describe('the description editor', () => {
  it('takes focus on open, and gives it back to Edit on Escape', async () => {
    const view = await mountReviewPanePR(detail());
    await fireEvent.click(view.getByTestId('review-description-edit'));
    const input = await waitFor(() => view.getByTestId('review-description-input'));
    expect(active()).toBe(input);
    await fireEvent.keyDown(input, { key: 'Escape' });
    await waitFor(() => expect(view.queryByTestId('review-description-editor')).toBeNull());
    await waitFor(() => expect(active()).toBe(view.getByTestId('review-description-edit')));
  });

  it('does not take focus again when the text comes back from Preview', async () => {
    setBindingMock('ParseCommentSuggestions', async () => []);
    const view = await mountReviewPanePR(detail());
    await fireEvent.click(view.getByTestId('review-description-edit'));
    await waitFor(() => expect(active()).toBe(view.getByTestId('review-description-input')));
    const toggle = view.getByTestId('review-description-preview');
    await fireEvent.click(toggle);
    await waitFor(() => expect(view.queryByTestId('review-description-input')).toBeNull());
    const focus = vi.spyOn(HTMLTextAreaElement.prototype, 'focus');
    try {
      await fireEvent.click(toggle);
      const input = await waitFor(() => view.getByTestId('review-description-input'));
      await waitFor(() => expect(active()).toBe(input));
      await new Promise((done) => setTimeout(done, 0));
      // Only the toggle's own hand-back (with the caret) focuses it.
      expect(focus).toHaveBeenCalledTimes(1);
    } finally {
      focus.mockRestore();
    }
  });
});

describe('a comment editor', () => {
  it('takes focus when its host asks, and only then', () => {
    const props = { body: '', onBodyChange: () => {}, primary: { label: 'Comment', run: () => {} }, onCancel: () => {} };
    const asked = render(ReviewCommentEditorShell, { ...props, takeFocus: () => true });
    expect(active()).toBe(asked.container.querySelector('textarea'));
    asked.unmount();
    document.body.focus();
    const unasked = render(ReviewCommentEditorShell, { ...props, takeFocus: () => false });
    expect(active()).not.toBe(unasked.container.querySelector('textarea'));
  });
});

describe('the merge commit message editor', () => {
  it('gives focus back to the Merge menu when it closes with focus in it', async () => {
    setBindingMock('GetPRMergeMessage', async () => ({ title: 'Default title', body: '' }));
    const view: ReviewPaneView = await mountReviewPanePR(detail());
    await fireEvent.click(view.getByTestId('review-merge-trigger'));
    const menu = await waitFor(() => view.getByTestId('review-merge-menu'));
    await fireEvent.click(within(menu).getByTestId('review-merge-edit-message'));
    const title = await waitFor(() => view.getByTestId('review-merge-message-title'));
    await waitFor(() => expect(active()).toBe(title));
    await fireEvent.keyDown(title, { key: 'Escape' });
    await waitFor(() => expect(view.queryByTestId('review-merge-message')).toBeNull());
    await waitFor(() => expect(active()).toBe(view.getByTestId('review-merge-trigger')));
  });
});

describe('the Bypass of a changes-requested row', () => {
  it('gets focus back when a refusal leaves it on the row, after the pending write dropped focus', async () => {
    let refuse!: (error: Error) => void;
    setBindingMock('BypassPRRequestedChanges', () => new Promise((_, reject) => { refuse = reject; }));
    const view = await mountReviewPanePR(detail({
      manage: { reviewers: [], assignees: [], labels: [], can: { ...CAN, bypass: true } },
      readiness: { state: 'blocked', blockers: [{ kind: 'changes_requested', text: 'Changes requested', changeRequests: [{ reviewId: 'R1', authorLogin: 'kchen' }], bypassable: true }], settled: [] },
    }));
    await fireEvent.click(view.getByTestId('review-pr-readiness'));
    const bypass = await waitFor(() => view.getByTestId('review-merge-row-bypass'));
    await fireEvent.click(bypass);
    await waitFor(() => expect(view.getByTestId('review-merge-row-bypass')).toHaveAttribute('aria-busy', 'true'));
    // A browser drops focus from the button its pending state disables;
    // happy-dom keeps it, so it leaves through a field that goes.
    const gone = document.body.appendChild(document.createElement('input'));
    gone.focus();
    gone.remove();
    expect(active()).toBe(document.body);
    refuse(new Error('GitHub refused this.'));
    await waitFor(() => expect(view.getByTestId('review-merge-change-request-error-message')).toHaveTextContent('GitHub refused this.'));
    await waitFor(() => expect(active()).toBe(view.getByTestId('review-merge-row-bypass')));
  });
});

describe('the pickers', () => {
  it("focus the Dismiss popover's reason once it is placed", async () => {
    const view = await mountReviewPanePR(detail({
      readiness: { state: 'blocked', blockers: [{ kind: 'changes_requested', text: 'Changes requested', changeRequests: [{ reviewId: 'R1', authorLogin: 'kchen' }], bypassable: false }], settled: [] },
    }));
    await fireEvent.click(view.getByTestId('review-pr-readiness'));
    await fireEvent.click(await waitFor(() => view.getByTestId('review-merge-row-dismiss')));
    const reason = await waitFor(() => view.getByTestId('review-dismiss-reason'));
    await waitFor(() => expect(active()).toBe(reason));
  });

  it("focus the reviewers picker's search field once it is placed", async () => {
    setBindingMock('SearchPRCandidates', async () => ({ people: [{ login: 'jdoe', name: 'Jane Doe' }], labels: [], more: false }));
    const view = await mountReviewPanePR(detail());
    const section = view.getByTestId('review-pr-details');
    if (section.getAttribute('data-open') !== 'true') await fireEvent.click(section.querySelector('button[aria-expanded]')!);
    await fireEvent.click(await waitFor(() => view.getByTestId('review-details-edit-reviewers')));
    const picker = await waitFor(() => view.getByTestId('review-picker'));
    await waitFor(() => expect(active()).toBe(picker.querySelector('input[role="combobox"]')));
  });

  it('focus the first reaction of the Add reaction popover once it is placed', async () => {
    const comment: ReviewComment = {
      id: 'c1', authorLogin: 'octo', body: 'b', createdAt: '2026-01-01T00:00:00Z', databaseID: 1, viewerCanEdit: false, viewerCanDelete: false,
    };
    const thread: ReviewThread = { id: 't1', path: 'a.ts', line: 1, side: 'right', isResolvable: true, isResolved: false, isOutdated: false, comments: [comment] };
    const reactions = {
      available: true, canAdd: true, withheld: null,
      refused: () => null, reactionsOf: () => [], pending: () => false, error: () => null,
      toggle: vi.fn(async () => {}), pickerOpen: () => true, setPickerOpen: vi.fn(),
    } satisfies ReviewReactions;
    const anchor = document.body.appendChild(document.createElement('button'));
    try {
      render(ReviewReactionPicker, { props: { reactions, owner: 'copy-1', thread, comment, anchor } });
      await waitFor(() => expect(active()).toBe(document.querySelector('[data-testid="review-reaction-option"]')));
    } finally {
      anchor.remove();
    }
  });
});
