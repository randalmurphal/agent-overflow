import { afterEach, describe, expect, it, vi } from 'vitest';
import { createCommentWrites, type CommentWrites } from './reviewCommentWrites.svelte';
import { createReviewPRIdentity, type ReviewPRIdentity } from './reviewPRIdentity.svelte';
import { setFrontendDiagnosticObserverForTest } from '../utils/frontendErrorCapture';
import { HOME_BACKEND } from '../transport/backendKey';
import type { PRRef } from '../utils/prReference';

const REF: PRRef = { forge: 'github', host: 'github.com', namespace: 'owner', repo: 'repo', number: 5 };

let identity: ReviewPRIdentity | null = null;
let writes: CommentWrites | null = null;

function open(refreshThreads: () => Promise<void>): CommentWrites {
  identity = createReviewPRIdentity(() => 'pr-5');
  writes = createCommentWrites({
    backend: HOME_BACKEND,
    prIdentity: identity,
    ref: () => REF,
    entityKey: () => 'pr-5',
    launch: () => 'launch-1',
    updateFailing: () => false,
    withheld: () => null,
    refreshThreads,
    showPostedComment: () => undefined,
  });
  return writes;
}

afterEach(() => {
  writes?.dispose();
  identity?.dispose();
  writes = null;
  identity = null;
  vi.restoreAllMocks();
});

describe('a comment write answered with no seq', () => {
  it('settles once the threads are read again', async () => {
    const refresh = vi.fn(async () => undefined);
    const settled = vi.fn<(shown: Promise<void>) => void>();
    const accepted = await open(refresh).run('editor:e1', async () => ({ seq: 0 }), settled);
    expect(accepted).toBe(true);
    expect(refresh).toHaveBeenCalledTimes(1);
    expect(settled).toHaveBeenCalledTimes(1);
    await expect(settled.mock.calls[0]![0]).resolves.toBeUndefined();
  });

  it('settles and records a diagnostic when the threads cannot be read again', async () => {
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => undefined);
    const observed = vi.fn();
    setFrontendDiagnosticObserverForTest(observed);
    const settled = vi.fn<(shown: Promise<void>) => void>();
    const failure = new Error('forge unreachable');
    await open(() => Promise.reject(failure)).run('editor:e1', async () => ({ seq: 0 }), settled);

    await expect(settled.mock.calls[0]![0]).resolves.toBeUndefined();
    expect(observed).toHaveBeenCalledWith('review comment write: threads refresh failed', 'forge unreachable');
    expect(warn).toHaveBeenCalledWith('review comment write: threads refresh failed', failure);
  });
});
