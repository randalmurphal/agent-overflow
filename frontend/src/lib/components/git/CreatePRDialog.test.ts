import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';
import CreatePRDialog from './CreatePRDialog.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { __seedGitStatusForTest } from '../../stores/gitStatusStore.svelte';
import { __setTransportStatusForTest } from '../../stores/transportStatus.svelte';
import { getToasts, removeToast } from '../../stores/toast.svelte';
import type { GitActionOutcome, GitActionResult, GitStatus } from '../../types/git';
import { DisconnectedError, TransportError } from '../../transport/wsClient';
import { buildPane, makeThread } from '../../../test/helpers/chat';

// Partial mock: only the snapshot is pinned (see CommitDialog.test.ts).
vi.mock('../../stores/transportStatus.svelte', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../stores/transportStatus.svelte')>()),
  getTransportStatus: () => ({ status: 'connected', nextAttemptAt: null }),
}));

// makeThread's default checkout, which is the git-status store key the
// dialog reads its forge through.
const WORKSPACE = '/tmp/workspace';

function status(overrides: Partial<GitStatus> = {}): GitStatus {
  return {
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
    ...overrides,
  };
}

function fields() {
  return {
    title: document.getElementById('create-pr-title') as HTMLInputElement,
    body: document.getElementById('create-pr-body') as HTMLTextAreaElement,
    draft: document.getElementById('create-pr-draft') as HTMLInputElement,
  };
}

async function mount(s: GitStatus = status()) {
  const pane = await buildPane(makeThread());
  __seedGitStatusForTest(WORKSPACE, s);
  const onClose = vi.fn();
  const rendered = render(CreatePRDialog, { props: { pane, open: true, onClose } });
  return { pane, onClose, ...rendered };
}

describe('<CreatePRDialog>', () => {
  beforeEach(() => {
    for (const toast of getToasts()) removeToast(toast.id);
  });

  it('opens with empty fields, draft unchecked, and submit disabled', async () => {
    const { getByTestId, getByText } = await mount(status({ branch: 'feature/login' }));
    const { title, body, draft } = fields();
    expect(title.value).toBe('');
    expect(body.value).toBe('');
    expect(draft.checked).toBe(false);
    expect((getByTestId('create-pr-submit') as HTMLButtonElement).disabled).toBe(true);
    expect(getByText('Create Pull Request')).toBeInTheDocument();
    expect(getByTestId('create-pr-submit').textContent?.trim()).toBe('Create PR');
  });

  it('uses merge request labels for a gitlab forge', async () => {
    const { getByTestId, getByText } = await mount(status({ forge: 'gitlab' }));
    expect(getByText('Create Merge Request')).toBeInTheDocument();
    expect(getByTestId('create-pr-submit').textContent?.trim()).toBe('Create MR');
    expect(fields().title.placeholder).toBe('MR title');
  });

  it('submits the trimmed title, body and draft flag, toasts the URL and closes', async () => {
    const create = setBindingMock('GitCreatePR', async () => ({
      action: 'pr',
      prUrl: 'https://github.com/o/r/pull/7',
    } as GitActionResult));
    const { pane, onClose, getByTestId } = await mount();
    const { title, body, draft } = fields();
    await fireEvent.input(title, { target: { value: '  Add login  ' } });
    await fireEvent.input(body, { target: { value: 'Supports SSO.\n' } });
    await fireEvent.click(draft);
    expect((getByTestId('create-pr-submit') as HTMLButtonElement).disabled).toBe(false);

    await fireEvent.click(getByTestId('create-pr-submit'));

    await waitFor(() => expect(onClose).toHaveBeenCalledTimes(1));
    expect(create).toHaveBeenCalledWith(pane.workspace, 'Add login', 'Supports SSO.', true, expect.any(String));
    const toast = getToasts().at(-1);
    expect(toast?.type).toBe('success');
    expect(toast?.message).toBe('PR created: https://github.com/o/r/pull/7');
  });

  it('shows a result error inline and keeps the dialog open', async () => {
    setBindingMock('GitCreatePR', async () => ({
      action: 'pr',
      error: 'gh pr create failed: must push first',
    } as GitActionResult));
    const { onClose, getByTestId, findByRole } = await mount();
    await fireEvent.input(fields().title, { target: { value: 'Add login' } });
    await fireEvent.click(getByTestId('create-pr-submit'));

    const alert = await findByRole('alert');
    expect(alert.textContent).toContain('must push first');
    expect(onClose).not.toHaveBeenCalled();
    expect((getByTestId('create-pr-submit') as HTMLButtonElement).disabled).toBe(false);
    expect(fields().title.value).toBe('Add login');
  });

  it('shows a thrown error inline', async () => {
    setBindingMock('GitCreatePR', async () => {
      throw new Error('glab is not installed');
    });
    const { onClose, getByTestId, findByRole } = await mount(status({ forge: 'gitlab' }));
    await fireEvent.input(fields().title, { target: { value: 'Add login' } });
    await fireEvent.click(getByTestId('create-pr-submit'));

    const alert = await findByRole('alert');
    expect(alert.textContent).toContain('glab is not installed');
    expect(onClose).not.toHaveBeenCalled();
  });

  it('shows a pull request whose answer was lost as created once the computer says so', async () => {
    const create = setBindingMock('GitCreatePR', async () => {
      throw new TransportError('timeout', 'RPC 9 timed out after 735000ms');
    });
    const outcome = setBindingMock('GetGitActionOutcome', async () => ({
      state: 'succeeded',
      result: { action: 'pr', prUrl: 'https://github.com/o/r/pull/9' },
    } as GitActionOutcome));
    const { pane, onClose, getByTestId } = await mount();
    await fireEvent.input(fields().title, { target: { value: 'Add login' } });
    await fireEvent.click(getByTestId('create-pr-submit'));

    await waitFor(() => expect(onClose).toHaveBeenCalledTimes(1));
    expect(outcome).toHaveBeenCalledWith(pane.workspace, 'pr', create.mock.calls[0]![4]);
    expect(getToasts().at(-1)?.message).toBe('PR created: https://github.com/o/r/pull/9');
  });

  it('asks again on the next press while a lost pull request cannot be asked about, and never creates twice', async () => {
    const create = setBindingMock('GitCreatePR', async () => {
      throw new DisconnectedError('socket closed');
    });
    let asks = 0;
    const outcome = setBindingMock('GetGitActionOutcome', async () => {
      asks += 1;
      if (asks === 1) throw new DisconnectedError('socket closed');
      return { state: 'succeeded', result: { action: 'pr', prUrl: 'https://github.com/o/r/pull/10' } } as GitActionOutcome;
    });
    const { onClose, getByTestId, findByRole } = await mount();
    await fireEvent.input(fields().title, { target: { value: 'Add login' } });
    await fireEvent.click(getByTestId('create-pr-submit'));
    expect((await findByRole('alert')).textContent).toContain('may have landed');
    expect(onClose).not.toHaveBeenCalled();

    await waitFor(() => expect((getByTestId('create-pr-submit') as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(getByTestId('create-pr-submit'));
    await waitFor(() => expect(onClose).toHaveBeenCalledTimes(1));
    expect(create).toHaveBeenCalledTimes(1);
    expect(outcome.mock.calls[1]![2]).toBe(create.mock.calls[0]![4]);
  });

  it('says so when the computer has no record of a lost pull request', async () => {
    setBindingMock('GitCreatePR', async () => {
      throw new DisconnectedError('socket closed');
    });
    setBindingMock('GetGitActionOutcome', async () => ({ state: 'unknown' } as GitActionOutcome));
    const { onClose, getByTestId, findByRole } = await mount();
    await fireEvent.input(fields().title, { target: { value: 'Add login' } });
    await fireEvent.click(getByTestId('create-pr-submit'));
    expect((await findByRole('alert')).textContent).toContain('no record of this PR');
    expect(onClose).not.toHaveBeenCalled();
  });

  it('keeps naming the forge while the status is read again', async () => {
    setBindingMock('GitCreatePR', async () => {
      // The connection drops and the status is read again from nothing.
      __setTransportStatusForTest({ status: 'disconnected', nextAttemptAt: null });
      __setTransportStatusForTest({ status: 'connected', nextAttemptAt: null });
      return { action: 'pr', prUrl: 'https://gitlab.com/o/r/-/merge_requests/3' } as GitActionResult;
    });
    const { onClose, getByTestId } = await mount(status({ forge: 'gitlab' }));
    await fireEvent.input(fields().title, { target: { value: 'Add login' } });
    await fireEvent.click(getByTestId('create-pr-submit'));
    await waitFor(() => expect(onClose).toHaveBeenCalledTimes(1));
    expect(getToasts().at(-1)?.message).toBe('MR created: https://gitlab.com/o/r/-/merge_requests/3');
  });

  it('ignores a second submit while the first is in flight', async () => {
    let resolveCreate: (r: GitActionResult) => void = () => {};
    const create = setBindingMock('GitCreatePR', () => new Promise<GitActionResult>((resolve) => {
      resolveCreate = resolve;
    }));
    const { getByTestId } = await mount();
    await fireEvent.input(fields().title, { target: { value: 'Add login' } });
    await fireEvent.click(getByTestId('create-pr-submit'));
    await fireEvent.click(getByTestId('create-pr-submit'));
    expect(create).toHaveBeenCalledTimes(1);
    resolveCreate({ action: 'pr', prUrl: 'https://github.com/o/r/pull/8' });
  });
});
