import { SvelteMap } from 'svelte/reactivity';
import {
  CreateDiffReviewComment,
  DeleteDiffReviewComment,
  ListDiffReviewComments,
  UpdateDiffReviewComment,
} from './bindings';
import { createDraftSourceCache } from './draftSourceCache.svelte';
import { registerIdleCacheTrimmer } from './idleCacheTrim';
import { threadMachine } from './attachedBackends.svelte';
import { createStore } from '../utils/store.svelte';
import type { BackendKey } from '../transport/backendKey';
import type {
  DiffReviewComment,
  DiffReviewCommentInput,
  DiffReviewCommentUpdate,
  DiffReviewScope,
  SourceDiffReview,
} from '../types/models';

// `commentsBySource` holds the reactive cache surfaced via
// `getDiffReviewComments`, bounded with a surface's set held
// (draftSourceCache.svelte.ts). `fetchSeqBySource` is intentionally a plain
// `Map` so the synchronous fetch-bookkeeping (incrementing the seq before
// awaiting the fetch) does not read or write the reactive map. Mixing the
// two on a single SvelteMap entry caused `refreshDiffReviewComments`
// callers inside a `$effect` to read+write the same key synchronously
// and trip Svelte's update-depth guard.
const MAX_CACHED_DIFF_REVIEW_SOURCES = 16;
const store = createStore();
const fetchSeqBySource = store.collection(new Map<string, number>());
const sourceMetaByKey = store.collection(new Map<string, { threadId: string; scope: DiffReviewScope; sourceKey: string }>());
const holdCountByKey = store.collection(new Map<string, number>());
const inFlightByKey = store.collection(new Map<string, number>());
const commentsBySource = createDraftSourceCache(MAX_CACHED_DIFF_REVIEW_SOURCES, (key) => {
  fetchSeqBySource.delete(key);
  if (!holdCountByKey.has(key) && !inFlightByKey.has(key)) sourceMetaByKey.delete(key);
});
store.onReset(() => commentsBySource.clear());
const activeSourceByThread = store.collection(new SvelteMap<string, SourceDiffReview | null>());


function cacheKey(threadId: string, scope: DiffReviewScope, sourceKey: string): string {
  return `${threadId}:${scope}:${sourceKey}`;
}

/** A listed set in display order: by file, then line, then creation. Shared
 * with the PR-owned drafts (prDiffReviewComments.svelte.ts). */
export function normalizeComments(comments: readonly unknown[] | null | undefined): DiffReviewComment[] {
  return (comments ?? []).map((comment) => comment as DiffReviewComment).sort((a, b) => {
    const file = a.filePath.localeCompare(b.filePath);
    if (file !== 0) return file;
    const aLine = a.newLine || a.oldLine || 0;
    const bLine = b.newLine || b.oldLine || 0;
    if (aLine !== bLine) return aLine - bLine;
    return a.createdAt - b.createdAt;
  });
}

export function setActiveDiffReviewSource(threadId: string | null | undefined, scope: DiffReviewScope | null, sourceKey?: string): void {
  if (!threadId) return;
  if (!scope || !sourceKey) {
    activeSourceByThread.delete(threadId);
    return;
  }
  activeSourceByThread.set(threadId, { threadId, scope, sourceKey });
}

export function activeDiffReviewSourceForThread(threadId: string | null | undefined): SourceDiffReview | null {
  if (!threadId) return null;
  return activeSourceByThread.get(threadId) ?? null;
}

export function getDiffReviewComments(
  threadId: string | null | undefined,
  scope: DiffReviewScope | null | undefined,
  sourceKey: string | null | undefined,
): readonly DiffReviewComment[] {
  if (!threadId || !scope || !sourceKey) return [];
  return commentsBySource.get(cacheKey(threadId, scope, sourceKey)) ?? [];
}

export function getActiveDraftDiffReviewComments(threadId: string | null | undefined): readonly DiffReviewComment[] {
  const source = activeDiffReviewSourceForThread(threadId);
  if (!threadId || !source) return [];
  return getDiffReviewComments(threadId, source.scope, source.sourceKey).filter((comment) => comment.status === 'draft');
}

export async function refreshDiffReviewComments(
  threadId: string,
  scope: DiffReviewScope,
  sourceKey: string,
): Promise<readonly DiffReviewComment[]> {
  const key = cacheKey(threadId, scope, sourceKey);
  const fetchSeq = (fetchSeqBySource.get(key) ?? 0) + 1;
  fetchSeqBySource.set(key, fetchSeq);
  // Register source metadata and track the in-flight read before awaiting so
  // a review:comments-changed gap, live event, or last-hold release mid-fetch
  // keeps metadata alive and fences out the stale initial reply.
  sourceMetaByKey.set(key, { threadId, scope, sourceKey });
  inFlightByKey.set(key, (inFlightByKey.get(key) ?? 0) + 1);
  try {
    const comments = normalizeComments(await ListDiffReviewComments(threadId, scope, sourceKey));
    if ((fetchSeqBySource.get(key) ?? 0) !== fetchSeq) {
      return commentsBySource.get(key) ?? [];
    }
    sourceMetaByKey.set(key, { threadId, scope, sourceKey });
    commentsBySource.put(key, comments);
    return comments;
  } finally {
    const remaining = (inFlightByKey.get(key) ?? 1) - 1;
    if (remaining <= 0) {
      inFlightByKey.delete(key);
      if (!commentsBySource.has(key) && !holdCountByKey.has(key)) {
        sourceMetaByKey.delete(key);
        fetchSeqBySource.delete(key);
      }
    } else {
      inFlightByKey.set(key, remaining);
    }
  }
}

/** Keeps one set in the cache while a surface shows it (the review pane's
 * source, the composer's active one). Answers its release. */
export function holdDiffReviewComments(threadId: string, scope: DiffReviewScope, sourceKey: string): () => void {
  const key = cacheKey(threadId, scope, sourceKey);
  sourceMetaByKey.set(key, { threadId, scope, sourceKey });
  holdCountByKey.set(key, (holdCountByKey.get(key) ?? 0) + 1);
  const release = commentsBySource.hold(key);
  let released = false;
  return () => {
    if (released) return;
    released = true;
    release();
    const next = (holdCountByKey.get(key) ?? 1) - 1;
    if (next <= 0) {
      holdCountByKey.delete(key);
      if (!commentsBySource.has(key) && !inFlightByKey.has(key)) {
        sourceMetaByKey.delete(key);
        fetchSeqBySource.delete(key);
      }
    } else {
      holdCountByKey.set(key, next);
    }
  };
}

export async function createDiffReviewComment(
  threadId: string,
  input: DiffReviewCommentInput,
): Promise<DiffReviewComment> {
  const comment = await CreateDiffReviewComment(threadId, input);
  await refreshDiffReviewComments(threadId, input.scope, input.sourceKey);
  return comment as DiffReviewComment;
}

export async function updateDiffReviewComment(
  threadId: string,
  scope: DiffReviewScope,
  sourceKey: string,
  commentId: string,
  input: DiffReviewCommentUpdate,
): Promise<DiffReviewComment> {
  const comment = await UpdateDiffReviewComment(threadId, commentId, input);
  await refreshDiffReviewComments(threadId, scope, sourceKey);
  return comment as DiffReviewComment;
}

export async function deleteDiffReviewComment(
  threadId: string,
  scope: DiffReviewScope,
  sourceKey: string,
  commentId: string,
): Promise<void> {
  await DeleteDiffReviewComment(threadId, commentId);
  await refreshDiffReviewComments(threadId, scope, sourceKey);
}

/**
 * Re-read one diff-review set after any client wrote to it, but only where
 * this client is already holding it — `refreshDiffReviewComments` creates the
 * cache entry, so an unconditional reaction would make every client cache
 * every set anyone comments on.
 */
export async function resyncDiffReviewComments(
  threadId: string | null | undefined,
  scope: DiffReviewScope | null | undefined,
  sourceKey: string | null | undefined,
): Promise<void> {
  if (!threadId || !scope || !sourceKey) return;
  const key = cacheKey(threadId, scope, sourceKey);
  if (!commentsBySource.has(key) && !sourceMetaByKey.has(key)) return;
  await refreshDiffReviewComments(threadId, scope, sourceKey);
}

/**
 * Re-read every cached diff-review comment set belonging to `backend` after a
 * `review:comments-changed` transport gap.
 */
export async function resyncHeldDiffReviewComments(backend: BackendKey): Promise<void> {
  const targets = [...sourceMetaByKey.values()].filter(
    (meta) => threadMachine(meta.threadId, null) === backend,
  );
  await Promise.all(targets.map((meta) =>
    refreshDiffReviewComments(meta.threadId, meta.scope, meta.sourceKey).catch((err) => {
      console.error('diffReviewComments: gap resync failed:', err);
    }),
  ));
}

export function replaceDiffReviewCommentsForTest(
  threadId: string,
  scope: DiffReviewScope,
  sourceKey: string,
  comments: readonly DiffReviewComment[],
): void {
  const key = cacheKey(threadId, scope, sourceKey);
  sourceMetaByKey.set(key, { threadId, scope, sourceKey });
  commentsBySource.put(key, normalizeComments(comments));
}

export function clearActiveDiffReviewSourceForThread(threadId: string): void {
  activeSourceByThread.delete(threadId);
}

const wiring = store.wiring((life) => {
  life.add(registerIdleCacheTrimmer(() => commentsBySource.trim()));
});

/** Trims cold comment sources when idle: wired at boot by stores/wireAppStores.ts. */
export function wireDiffReviewComments(): () => void {
  return wiring();
}
