// "Open with agent" on the page's selected PR (docs/specs/pull-requests.md,
// "The page"): the threads already on it, a new thread in a linked
// worktree on its head, the project's threads, and sending the pinned
// review's drafts to one of them. A thread it opens goes in a new pane
// beside the page, which stays. Every call is pinned to the computer the
// page lists.

import { untrack } from 'svelte';
import { SvelteMap } from 'svelte/reactivity';
import { GetThread, ListThreadsOnPR, OpenPRThread } from './bindings';
import type { PRThread } from './bindings';
import { openThreadBesidePane, syncThreadReply } from './panes.svelte';
import { listedPR, onPullsPageDetached, pullsPageAttachment, pullsPageBackend, selectedPR, type PullsSelection } from './pullsPage.svelte';
import { currentPinnedReviewState, reviewSubjectForPR } from './reviewPanePinned.svelte';
import { revealProject } from './sidebarEntryContinuity.svelte';
import { threadRowFrameMark } from './threadRowFrames';
import { getThreads, prependThreadReply } from './threads.svelte';
import { getThreadStatus } from './threadStatuses.svelte';
import { addErrorToast } from './toast.svelte';
import { pullNumberLabel } from './pullRowView';
import type { BackendKey } from '../transport/backendKey';
import { withBackendTarget } from '../transport/backends';
import type { Thread } from '../types/models';
import { errString } from '../utils/errors';
import { relativeTime } from '../utils/format';
import { prReferenceWire } from '../utils/prReference';
import { createStore } from '../utils/store.svelte';

/** A thread the menu offers. */
export interface AgentThreadChoice {
  id: string;
  title: string;
  /** "running", "idle · 3d ago": the thread's live status and age. */
  detail: string;
}

interface ThreadsOnPR {
  /** The read that wrote the entry; a later read supersedes its answer. */
  request: object;
  /** The row key of the PR the threads were read for (the selected one,
   * or the row whose menu opened). */
  key: string;
  threads: readonly PRThread[];
  loading: boolean;
  error: string | null;
}

// By page pane, written wholesale, gone with the page: another client can
// start or remove a thread on the PR without touching anything this client
// holds, so each menu open reads again and an entry only bridges that read.
const store = createStore();
const threadsByPane = store.collection(new SvelteMap<string, ThreadsOnPR>());
const EMPTY: readonly AgentThreadChoice[] = Object.freeze([]);

function choice(id: string, title: string, updatedAt: number, backend: BackendKey): AgentThreadChoice {
  const age = updatedAt > 0 ? relativeTime(updatedAt, 'locale', backend) : '';
  return { id, title: title || 'Untitled thread', detail: [getThreadStatus(id), age].filter(Boolean).join(' · ') };
}

// The PR a call is about: the listed row `key` names (a row's menu), or
// the pane's selection when no key is given (the header's menu).
function targetPR(paneId: string, key?: string): PullsSelection | null {
  return key === undefined ? selectedPR(paneId) : listedPR(paneId, key);
}

/** Reads the threads on the PR (`key`, else the selected one); the menu
 * calls it on every open. The threads read before for the same PR stay on
 * screen meanwhile. */
export async function loadThreadsOnPR(paneId: string, key?: string): Promise<void> {
  const selection = untrack(() => targetPR(paneId, key));
  if (!selection || pullsPageAttachment(paneId) === null) return;
  const request = {};
  const held = untrack(() => threadsByPane.get(paneId));
  const threads = held?.key === selection.key ? held.threads : [];
  const write = (next: Omit<ThreadsOnPR, 'request' | 'key'>): void => {
    // A newer read, or the page detaching, supersedes this one.
    if (untrack(() => threadsByPane.get(paneId))?.request !== request) return;
    threadsByPane.set(paneId, { request, key: selection.key, ...next });
  };
  threadsByPane.set(paneId, { request, key: selection.key, threads, loading: true, error: null });
  try {
    const read = await withBackendTarget(selection.backend, () => ListThreadsOnPR({
      projectId: selection.projectId,
      pr: prReferenceWire(selection.pr),
      headRefName: selection.row.headRefName,
      crossRepository: selection.row.crossRepository,
    }));
    write({ threads: read ?? [], loading: false, error: null });
  } catch (err) {
    write({ threads, loading: false, error: errString(err) });
  }
}

// The pane's entry, when it was read for the PR the call is about.
function heldThreads(paneId: string, key?: string): { selection: PullsSelection; entry: ThreadsOnPR } | null {
  const selection = targetPR(paneId, key);
  const entry = selection ? threadsByPane.get(paneId) : undefined;
  return selection && entry?.key === selection.key ? { selection, entry } : null;
}

/** Reactive: the threads tracking the PR (`key`, else the selected one),
 * as last read. */
export function threadsOnPR(paneId: string, key?: string): readonly AgentThreadChoice[] {
  const held = heldThreads(paneId, key);
  if (!held) return EMPTY;
  return held.entry.threads.map((thread) => choice(thread.threadId, thread.title, thread.updatedAt, held.selection.backend));
}

export function threadsOnPRLoading(paneId: string, key?: string): boolean {
  return heldThreads(paneId, key)?.entry.loading ?? false;
}

export function threadsOnPRError(paneId: string, key?: string): string | null {
  return heldThreads(paneId, key)?.entry.error ?? null;
}

/**
 * The thread already on the selected PR's head branch: "New thread on
 * BRANCH" names this thread instead of starting a second one in its
 * checkout. A fork's head, the local pr/N branch the backend fetches, is
 * not matched: a new thread on it joins the checkout that has pr/N.
 */
export function newThreadCheckedOutBy(paneId: string, key?: string): AgentThreadChoice | null {
  const held = heldThreads(paneId, key);
  if (!held || held.selection.row.crossRepository) return null;
  const branch = held.selection.row.headRefName;
  const thread = held.entry.threads.find((candidate) => candidate.worktreeBranch !== '' && candidate.worktreeBranch === branch);
  return thread ? choice(thread.threadId, thread.title, thread.updatedAt, held.selection.backend) : null;
}

/** Reactive: the project's threads in the sidebar, for sending drafts. */
export function projectThreads(projectId: string, backend: BackendKey): readonly AgentThreadChoice[] {
  return getThreads()
    .filter((thread) => thread.projectId === projectId)
    .map((thread) => choice(thread.id, thread.title, thread.updatedAt, backend));
}

/** The draft a new thread on a PR opens with. */
export function prThreadSeed(selection: PullsSelection): string {
  return `Reviewing ${pullNumberLabel(selection.pr.forge, selection.pr.number)}: ${selection.row.title}\n${selection.row.url}`;
}

/**
 * Opens a thread on the head of the PR (`key`, else the selected one), in
 * the checkout that already has its branch or else a new linked worktree,
 * with the PR recorded for it, seeds its draft, and opens it in a new pane
 * beside the page. A failure after the thread exists removes it and a
 * worktree the call cut. Answers whether the thread opened.
 */
export async function openPRThread(paneId: string, key?: string): Promise<boolean> {
  const selection = targetPR(paneId, key);
  if (!selection) return false;
  const { backend, pr, row } = selection;
  const label = pullNumberLabel(pr.forge, pr.number);
  const mark = threadRowFrameMark();
  try {
    // The backend creates the worktree, the thread, the PR record and the
    // seeded draft inside one rollback, so nothing here undoes anything.
    const opened = await withBackendTarget(backend, () => OpenPRThread({
      projectId: selection.projectId,
      pr: prReferenceWire(pr),
      headRefName: row.headRefName,
      crossRepository: row.crossRepository,
      url: row.url,
      nodeId: row.nodeID ?? '',
      title: row.title,
      seed: prThreadSeed(selection),
    }));
    let thread = (await withBackendTarget(backend, () => GetThread(opened.threadId))) as Thread;
    thread = prependThreadReply(thread, mark);
    if (thread.projectId) revealProject(thread.projectId);
    await openThreadBesidePane(thread, paneId);
    return true;
  } catch (err) {
    addErrorToast(`Could not open a thread on ${label}: ${errString(err)}`, err);
    return false;
  }
}

/** Opens a thread already on the PR in a new pane beside the page. */
export async function openThread(paneId: string, threadId: string): Promise<boolean> {
  const backend = pullsPageBackend(paneId);
  try {
    const listed = getThreads().find((thread) => thread.id === threadId);
    const thread = listed ?? (backend === null ? null : ((await withBackendTarget(backend, () => GetThread(threadId))) as Thread));
    if (!thread) return false;
    await openThreadBesidePane(thread, paneId);
    return true;
  } catch (err) {
    addErrorToast(`Could not open the thread: ${errString(err)}`, err);
    return false;
  }
}

/** Sends the selected PR's review drafts to a thread: the pinned review
 * builds their excerpts from the diff it holds, and they are sent on the
 * turn that carries them. */
export async function sendDrafts(paneId: string, threadId: string): Promise<boolean> {
  const selection = selectedPR(paneId);
  if (!selection) return false;
  const state = currentPinnedReviewState(paneId);
  const subject = reviewSubjectForPR({ ownerPaneId: paneId, backend: selection.backend, projectId: selection.projectId, pr: selection.pr });
  if (!state || state.identity !== subject.identity) return false;
  const mark = threadRowFrameMark();
  try {
    const thread = await state.sendDraftsToThread(threadId);
    if (thread) syncThreadReply(thread, mark);
    return thread !== null;
  } catch (err) {
    addErrorToast(`Could not send the review comments: ${errString(err)}`, err);
    return false;
  }
}

const wiring = store.wiring((life) => {
  life.add(onPullsPageDetached((paneId) => threadsByPane.delete(paneId)));
});

/** Drops a detached page's thread list. The Pull requests page loads in a lazy chunk, so this wires itself as it loads. */
export function wirePullsPageAgent(): () => void {
  return wiring();
}

wirePullsPageAgent();
