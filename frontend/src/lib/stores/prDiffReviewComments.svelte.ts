// Line comment drafts a PR owns: the review pinned to one PR with no thread
// (the Pull requests page) writes them through the PR-owned bindings, which
// keep them in SQLite under the PR (docs/specs/pull-requests.md, "The
// page"). The same shape as a thread's set (diffReviewComments.svelte.ts):
// one list per (PR on its computer, scope, sourceKey), every write followed
// by a re-read, so a draft survives stepping through the list and a
// restart, and posts as a PR review or is sent to a thread. Writes from
// another client raise no event; this client sees them on its next read.

import { createDraftSourceCache } from './draftSourceCache.svelte';
import { registerIdleCacheTrimmer } from './idleCacheTrimRegistry';
import {
  CreatePRDiffReviewComment,
  DeletePRDiffReviewComment,
  ListPRDiffReviewComments,
  MarkPRDiffReviewCommentsSent,
  SendPRDiffReviewComments,
  UpdatePRDiffReviewComment,
} from './bindings';
import { normalizeComments } from './diffReviewComments.svelte';
import type { BackendKey } from '../transport/backendKey';
import { withBackendTarget } from '../transport/backends';
import { composeWorkspaceKey } from '../utils/workspaceKey';
import { prKey, prReferenceWire, type PRRef } from '../utils/prReference';
import { createStore } from '../utils/store.svelte';
import type {
  DiffReviewComment,
  DiffReviewCommentInput,
  DiffReviewCommentUpdate,
  DiffReviewScope,
  Thread,
} from '../types/models';

/** The PR whose drafts these are, on the computer that lists it. */
export interface PRDraftsTarget {
  backend: BackendKey;
  pr: PRRef;
}

export type SendPRDiffReviewCommentsInput = Parameters<typeof SendPRDiffReviewComments>[5];

const MAX_CACHED_PR_DRAFT_SOURCES = 16;
const EMPTY: readonly DiffReviewComment[] = Object.freeze([]);
const store = createStore();
// The latest read per source, by identity, so a read that outlives a reset
// never matches one begun after it. Plain, as diffReviewComments' seq map:
// a read's bookkeeping must not read or write the reactive cache it is
// about to fill.
const fetchBySource = store.collection(new Map<string, object>());
const commentsBySource = createDraftSourceCache(MAX_CACHED_PR_DRAFT_SOURCES, (key) => fetchBySource.delete(key));
store.onReset(() => commentsBySource.clear());

/** The computer PR key a target's drafts are held under. */
export function prDraftsKey(target: PRDraftsTarget): string {
  return composeWorkspaceKey(target.backend, prKey(target.pr));
}

function cacheKey(key: string, scope: DiffReviewScope, sourceKey: string): string {
  return `${key}\n${scope}\n${sourceKey}`;
}

/** The PR's comments for one source as last read, in display order.
 * Reactive; a stable empty list before the first read. */
export function getPRDiffReviewComments(
  key: string | null,
  scope: DiffReviewScope | null | undefined,
  sourceKey: string | null | undefined,
): readonly DiffReviewComment[] {
  if (!key || !scope || !sourceKey) return EMPTY;
  return commentsBySource.get(cacheKey(key, scope, sourceKey)) ?? EMPTY;
}

/** Reads the PR's comments for one source. A read superseded by a later
 * one for the same source keeps the later answer. */
export async function refreshPRDiffReviewComments(
  target: PRDraftsTarget,
  scope: DiffReviewScope,
  sourceKey: string,
): Promise<readonly DiffReviewComment[]> {
  const key = cacheKey(prDraftsKey(target), scope, sourceKey);
  const read = {};
  fetchBySource.set(key, read);
  const wire = prReferenceWire(target.pr);
  let comments: DiffReviewComment[];
  try {
    comments = normalizeComments(await withBackendTarget(target.backend, () => ListPRDiffReviewComments(wire, scope, sourceKey)));
  } catch (err) {
    if (fetchBySource.get(key) === read && !commentsBySource.has(key)) fetchBySource.delete(key);
    throw err;
  }
  if (fetchBySource.get(key) !== read) return commentsBySource.get(key) ?? EMPTY;
  commentsBySource.put(key, comments);
  return comments;
}

/** Keeps one set in the cache while the pinned review shows it. Answers
 * its release. */
export function holdPRDiffReviewComments(key: string, scope: DiffReviewScope, sourceKey: string): () => void {
  return commentsBySource.hold(cacheKey(key, scope, sourceKey));
}

export async function createPRDiffReviewComment(target: PRDraftsTarget, input: DiffReviewCommentInput): Promise<DiffReviewComment> {
  const wire = prReferenceWire(target.pr);
  const comment = await withBackendTarget(target.backend, () => CreatePRDiffReviewComment(wire, input));
  await refreshPRDiffReviewComments(target, input.scope, input.sourceKey);
  return comment as DiffReviewComment;
}

export async function updatePRDiffReviewComment(
  target: PRDraftsTarget,
  scope: DiffReviewScope,
  sourceKey: string,
  commentId: string,
  update: DiffReviewCommentUpdate,
): Promise<DiffReviewComment> {
  const wire = prReferenceWire(target.pr);
  const comment = await withBackendTarget(target.backend, () => UpdatePRDiffReviewComment(wire, commentId, update));
  await refreshPRDiffReviewComments(target, scope, sourceKey);
  return comment as DiffReviewComment;
}

/** Deletes a draft, or resolves one already sent. */
export async function deletePRDiffReviewComment(
  target: PRDraftsTarget,
  scope: DiffReviewScope,
  sourceKey: string,
  commentId: string,
): Promise<void> {
  const wire = prReferenceWire(target.pr);
  await withBackendTarget(target.backend, () => DeletePRDiffReviewComment(wire, commentId));
  await refreshPRDiffReviewComments(target, scope, sourceKey);
}

/** Settles drafts a PR review posted to the forge. */
export async function markPRDiffReviewCommentsSent(
  target: PRDraftsTarget,
  scope: DiffReviewScope,
  sourceKey: string,
  commentIds: readonly string[],
): Promise<void> {
  const wire = prReferenceWire(target.pr);
  await withBackendTarget(target.backend, () => MarkPRDiffReviewCommentsSent(wire, scope, sourceKey, [...commentIds]));
  await refreshPRDiffReviewComments(target, scope, sourceKey);
}

/** Hands drafts to a thread as a review message; they are sent on the turn
 * that carries them. Answers the thread row. */
export async function sendPRDiffReviewComments(
  target: PRDraftsTarget,
  threadId: string,
  scope: DiffReviewScope,
  sourceKey: string,
  commentIds: readonly string[],
  input: SendPRDiffReviewCommentsInput,
): Promise<Thread> {
  const wire = prReferenceWire(target.pr);
  const thread = await withBackendTarget(target.backend, () =>
    SendPRDiffReviewComments(wire, threadId, scope, sourceKey, [...commentIds], input));
  await refreshPRDiffReviewComments(target, scope, sourceKey);
  return thread as Thread;
}

const wiring = store.wiring((life) => {
  life.add(registerIdleCacheTrimmer(() => commentsBySource.trim()));
});

/** Trims cold draft sources when idle; wired on load because this store lives outside the startup graph. */
export function wirePrDiffReviewComments(): () => void {
  return wiring();
}
wirePrDiffReviewComments();
