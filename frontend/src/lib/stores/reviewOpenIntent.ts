// Leaf types, subject builder, and pending-open coordination shared between
// `threadPaneCompanions.ts` (`openReviewCompanion`) and the lazy
// `reviewPane.svelte.ts` store. Only imports `companionSubject.ts` from
// `stores/` so the review companion boundary stays outside store cycles.

import type { BackendKey } from '../transport/backendKey';
import type { WorkspaceRef } from '../types/git';
import type { DiffReviewScope, Thread } from '../types/models';
import type { PRRef } from '../utils/prReference';
import { createStore } from '../utils/store.svelte';
import { companionSubjectKey } from './companionSubject';

export type ReviewScope = DiffReviewScope;

/**
 * Whether a person initiated this read (clicking Review, picking a scope,
 * hitting Refresh). Only attended reads may prompt for git credentials or
 * arm the PR pump's retry; every entry point defaults to unattended.
 */
export interface ReadIntent {
  userInitiated?: boolean;
}

/** The PR a review with no thread is pinned to, and the computer that
 * listed it: every PR and workspace call of the review routes there. */
export interface PinnedReviewPR {
  readonly pr: PRRef;
  readonly backend: BackendKey;
}

/**
 * What a review pane is looking at. The values travel together because
 * they answer different questions and only agree by accident:
 * `identity` keys the registry (a draft placeholder has one without a row),
 * `threadId` is the REAL row and is null until the draft materializes,
 * `rowId` is the pane's thread row id (a draft placeholder's synthetic one)
 * and owns the diff span-cache entries, which thread switch, delete and
 * draft materialization address by row id, and `workspace` is the checkout
 * every workspace-scoped RPC addresses. `pinned` is set only by
 * `reviewSubjectForPR`: the review is of that PR alone, with no thread.
 */
export interface ReviewSubject {
  readonly identity: string;
  readonly threadId: string | null;
  readonly rowId: string;
  readonly workspace: WorkspaceRef;
  readonly pinned?: PinnedReviewPR;
}

export interface OpenReviewCompanionOpts extends ReadIntent {
  scope?: ReviewScope;
  filePath?: string;
  /** Edits scope: the edit tool call to pin on load. */
  editItemId?: string;
}

export interface PendingReviewOpen {
  readonly deferInitialLoad: boolean;
  readonly userInitiated: boolean;
}

export type PendingReviewOpenToken = object;

interface PendingOpenEntry extends PendingReviewOpen {
  readonly token: PendingReviewOpenToken;
  readonly identity: string;
}

const store = createStore();
const pendingOpens = store.collection(new Map<string, PendingOpenEntry>());

/** Record an in-flight `openReviewCompanion` intent and return its unique token.
 *  Tokens compare by object identity so an open that outlives a store reset can
 *  never collide with one begun after it. */
export function claimPendingReviewOpen(
  sourcePaneId: string,
  identity: string,
  intent: PendingReviewOpen,
): PendingReviewOpenToken {
  const token: PendingReviewOpenToken = {};
  pendingOpens.set(sourcePaneId, { token, identity, ...intent });
  return token;
}

/** Consume the pending open only if `token` is still the latest entry. */
export function consumePendingReviewOpen(sourcePaneId: string, token: PendingReviewOpenToken): boolean {
  if (pendingOpens.get(sourcePaneId)?.token !== token) return false;
  pendingOpens.delete(sourcePaneId);
  return true;
}

/** Clear `token` on failure if it is still current. */
export function releasePendingReviewOpen(sourcePaneId: string, token: PendingReviewOpenToken): void {
  if (pendingOpens.get(sourcePaneId)?.token === token) pendingOpens.delete(sourcePaneId);
}

/** The one place a review subject is built. Structural in the pane so both
 *  `ThreadPane` and the narrower `PanelContext` projection satisfy it. */
export function reviewSubjectForPane(pane: {
  threadId: string | null;
  thread: Thread | null;
  workspace: WorkspaceRef | null;
}): ReviewSubject | null {
  const workspace = pane.workspace;
  if (!pane.thread || !workspace) return null;
  return {
    identity: companionSubjectKey(pane),
    threadId: pane.threadId,
    rowId: pane.thread.id,
    workspace,
  };
}

/**
 * Read any in-flight `openReviewCompanion` intent for `sourcePaneId` and
 * `identity`. When `ReviewPane.svelte` mounts while the lazy `reviewPane`
 * module import from `openReviewCompanion` is still settling, this tells
 * `reviewStateForPane` to defer its default-scope load and preserve
 * `userInitiated` until `openReviewCompanion` finishes applying the explicit
 * scope / edit pin.
 */
export function peekPendingReviewOpen(
  sourcePaneId: string,
  identity: string,
): PendingReviewOpen | null {
  const entry = pendingOpens.get(sourcePaneId);
  if (!entry || entry.identity !== identity) return null;
  return {
    deferInitialLoad: entry.deferInitialLoad,
    userInitiated: entry.userInitiated,
  };
}
