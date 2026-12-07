import { fireEvent, render } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';
import ReviewCommentThread from './ReviewCommentThread.svelte';
import type { DiffReviewComment } from '../../types/models';
import { rawProps } from '../../../test/helpers/rawProps.svelte';

const comment: DiffReviewComment = {
  id: 'c1',
  threadId: 't1',
  scope: 'workspace',
  sourceKey: 'sk',
  filePath: 'src/a.ts',
  status: 'draft',
  newLine: 5,
  side: 'new',
  selectedText: 'const x = 1;',
  body: 'original body',
  createdAt: 1,
  updatedAt: 1,
};

// The edit's text is the owner's: these props hold it as the review state does.
function editableProps(overrides: Partial<{ onUpdate: (id: string, body: string) => Promise<void> | void; onDelete: (id: string) => Promise<void> | void }> = {}) {
  const props = rawProps({
    comment,
    editBody: null as string | null,
    onEditBodyChange: (_id: string, body: string | null) => { props.editBody = body; },
    onUpdate: vi.fn() as (id: string, body: string) => Promise<void> | void,
    onDelete: vi.fn() as (id: string) => Promise<void> | void,
    ...overrides,
  });
  return props;
}

async function setupEditing() {
  const onUpdate = vi.fn();
  const props = editableProps({ onUpdate });
  const view = render(ReviewCommentThread, props);
  await fireEvent.click(view.getByLabelText('Edit'));
  const textarea = view.container.querySelector('textarea')!;
  return { onUpdate, textarea };
}

describe('<ReviewCommentThread> edit keyboard save', () => {
  it.each([
    ['saves on Ctrl+Enter', { ctrlKey: true }, [['c1', 'original body']]],
    ['saves on Cmd+Enter (macOS)', { metaKey: true }, [['c1', 'original body']]],
    ['does not save on plain Enter', {}, []],
  ])('%s', async (_name, modifier, saves) => {
    const { onUpdate, textarea } = await setupEditing();
    await fireEvent.keyDown(textarea, { key: 'Enter', ...modifier });
    expect(onUpdate.mock.calls).toEqual(saves);
  });
});

describe('<ReviewCommentThread> card', () => {
  it('labels the draft as yours with a draft chip and no orphaned chip', () => {
    const view = render(ReviewCommentThread, editableProps());
    expect(view.getByText('You')).toBeTruthy();
    expect(view.getByText('draft')).toBeTruthy();
    expect(view.queryByText('orphaned')).toBeNull();
    expect(view.getByTestId('review-avatar')).toBeTruthy();
  });

  it('marks a draft whose line left the diff as orphaned', () => {
    const view = render(ReviewCommentThread, { ...editableProps(), orphaned: true });
    expect(view.getByText('orphaned')).toBeTruthy();
  });

  it('offers Edit and Delete as icon buttons, and Delete deletes this comment', async () => {
    const onDelete = vi.fn();
    const view = render(ReviewCommentThread, editableProps({ onDelete }));
    expect(view.getByLabelText('Edit').tagName).toBe('BUTTON');
    const remove = view.getByLabelText('Delete');
    expect(remove.tagName).toBe('BUTTON');
    await fireEvent.click(remove);
    expect(onDelete).toHaveBeenCalledWith('c1');
  });
});

// The review-pane store shows these failures; the card only stops being busy.
describe('<ReviewCommentThread> failed writes', () => {
  it.each([
    ['rejects', () => Promise.reject(new Error('refused'))],
    ['throws at once', () => { throw new Error('refused'); }],
  ])('is ready again when a delete %s', async (_name, fail) => {
    const onDelete = vi.fn(fail);
    const view = render(ReviewCommentThread, editableProps({ onDelete }));
    const remove = view.getByLabelText('Delete') as HTMLButtonElement;
    await fireEvent.click(remove);
    expect(onDelete).toHaveBeenCalledTimes(1);
    await vi.waitFor(() => expect(remove.disabled).toBe(false));
  });

  it.each([
    ['rejects', () => Promise.reject(new Error('refused'))],
    ['throws at once', () => { throw new Error('refused'); }],
  ])('can save again when an update %s', async (_name, fail) => {
    const onUpdate = vi.fn(fail);
    const view = render(ReviewCommentThread, editableProps({ onUpdate }));
    await fireEvent.click(view.getByLabelText('Edit'));
    const textarea = view.container.querySelector('textarea')!;
    await fireEvent.keyDown(textarea, { key: 'Enter', ctrlKey: true });
    await vi.waitFor(() => expect(onUpdate).toHaveBeenCalledTimes(1));
    await vi.waitFor(async () => {
      await fireEvent.keyDown(textarea, { key: 'Enter', ctrlKey: true });
      expect(onUpdate).toHaveBeenCalledTimes(2);
    });
  });
});
