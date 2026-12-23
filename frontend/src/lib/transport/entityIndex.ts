// Entity ownership for routing. Projects have globally unique IDs; moves keep
// the conversation ID and advance a durable ownership epoch. Keep backend
// identity in this index, not duplicated on every sidebar row. Thread rows carry
// the epoch because offline catalogs must remain orderable across computers.
//
// Lists, thread-row events and matching per-computer catalogs populate the
// index. Search/patch hints cannot displace an already known owner. An unknown
// entity routes to the sole attached computer; contradictory owners never get
// that fallback. Higher epochs supersede old cached rows and invalidate
// thread history/read state through the ownership notification.
//
// Thread/project ownership drives mounted controls, so those two maps track
// keyed reads. Routing hints are dropped on permanent delete and backend detach.

import { SvelteMap } from 'svelte/reactivity';
import { HOME_BACKEND, type BackendKey } from './backendKey';
import type { IdFamily } from './methodRoutes';
import type { WorkflowItemDetail, WorkflowRunMapView } from '../types/workflow';

// `rivals` are the other computers claiming the same epoch. Routing refuses a
// contested thread until a higher epoch settles it or one claimant remains
// attached. An entry is replaced, never mutated, so reactive readers see
// every change.
interface ThreadOwner { backend: BackendKey; epoch?: number; rivals?: readonly BackendKey[] }
const threads = new SvelteMap<string, ThreadOwner>();
// Ownership evidence only lives as long as the metadata requests it can
// invalidate. A late list may contain an archived ID this frontend has never
// indexed; forgetting the destination must not erase evidence for that read.
interface MetadataRead { claims: Map<string, ThreadOwner>; deletedProjects: Set<string>; deletedWorkflowItems: Set<string>; detached: boolean }
const metadataReads = new Map<BackendKey, Set<MetadataRead>>();
export interface ThreadMetadataRead {
  verify(result: unknown): void;
  readonly deletedProjects: ReadonlySet<string>;
  readonly deletedWorkflowItems: ReadonlySet<string>;
  release(): void;
}
const SYNC_THREADS_CATALOG_ID = 3307904322;

function openMetadataRead(backend: BackendKey): { held: MetadataRead; release: () => void } {
  const held: MetadataRead = { claims: new Map(), deletedProjects: new Set(), deletedWorkflowItems: new Set(), detached: false };
  let pending = metadataReads.get(backend);
  if (!pending) { pending = new Set(); metadataReads.set(backend, pending); }
  pending.add(held);
  return {
    held,
    release() {
      pending.delete(held);
      if (pending.size === 0 && metadataReads.get(backend) === pending) metadataReads.delete(backend);
    },
  };
}

function claimRejectsRow(claim: ThreadOwner, epoch: number, backend: BackendKey): boolean {
  const claimEpoch = claim.epoch ?? 0;
  return claimEpoch > epoch || (claimEpoch === epoch && (claim.rivals !== undefined || claim.backend !== backend));
}

export function captureThreadMetadataRead(methodId: number, backend: BackendKey): ThreadMetadataRead | undefined {
  const single = methodId === 1098302047; // GetThread
  const syncCatalog = methodId === SYNC_THREADS_CATALOG_ID;
  const ref = ROW_THREAD_REF_BY_METHOD[methodId];
  const projectRead =
    ROW_ENTITY_BY_METHOD[methodId] === 'project' ||
    SINGLE_ENTITY_BY_METHOD[methodId] === 'project';
  const workflowProjectRead =
    methodId === WORKFLOW_GET_ITEM_ID ||
    methodId === WORKFLOW_GET_RUN_MAP_ID ||
    RESULT_FAMILIES[methodId]?.family === 'workflowItem';
  if (!single && !syncCatalog && ROW_ENTITY_BY_METHOD[methodId] !== 'thread' && ref === undefined && !projectRead && !workflowProjectRead) return undefined;
  const { held, release } = openMetadataRead(backend);
  return {
    deletedProjects: held.deletedProjects,
    deletedWorkflowItems: held.deletedWorkflowItems,
    verify(result) {
      if (held.detached) throw new Error('Computer was removed during this read.');
      if (held.claims.size === 0 || projectRead || workflowProjectRead) return;
      const rows = single
        ? [result]
        : syncCatalog
          ? (Array.isArray((result as { threads?: unknown } | null)?.threads) ? (result as { threads: unknown[] }).threads : [])
          : Array.isArray(result) ? result : [];
      for (const row of rows) {
        if (!row || typeof row !== 'object') continue;
        const id = (row as Record<string, unknown>)[ref ?? 'id'];
        const claim = typeof id === 'string' ? held.claims.get(id) : undefined;
        if (!claim) continue;
        const epoch = typeof (row as { ownershipEpoch?: unknown }).ownershipEpoch === 'number'
          ? (row as { ownershipEpoch: number }).ownershipEpoch
          : 0;
        if (claimRejectsRow(claim, epoch, backend)) {
          throw new Error('Conversation ownership changed during this read. Refresh to load its current computer.');
        }
      }
    },
    release,
  };
}

export interface ThreadCatalogOwnershipGuard {
  /** Filter rows whose ownership was superseded by a newer or foreign claim while this read lived. */
  filter<T extends { id: string; ownershipEpoch?: number }>(rows: T[]): T[];
  release(): void;
}

/**
 * Capture live ownership claims for the full lifetime of a computer's thread
 * catalog share (across both the RPC and any held-groups phase) so fresh/delta
 * reconstruction cannot resurrect a migrated row after its destination detaches
 * while still admitting equal epochs for the same uncontested owner.
 */
export function captureThreadCatalogGuard(backend: BackendKey): ThreadCatalogOwnershipGuard {
  const { held, release } = openMetadataRead(backend);
  return {
    filter(rows) {
      if (held.detached) return [];
      if (held.claims.size === 0) return rows;
      return rows.filter((row) => {
        const claim = held.claims.get(row.id);
        if (!claim) return true;
        const epoch = typeof row.ownershipEpoch === 'number' ? row.ownershipEpoch : 0;
        return !claimRejectsRow(claim, epoch, backend);
      });
    },
    release,
  };
}

function invalidateMetadataClaim(threadId: string, claim: ThreadOwner): void {
  const snapshot = { ...claim };
  for (const pending of metadataReads.values()) {
    for (const read of pending) read.claims.set(threadId, snapshot);
  }
}

const ownershipListeners = new Set<(threadId: string, previousBackend: BackendKey) => void>();
export function onThreadOwnershipChanged(listener: (threadId: string, previousBackend: BackendKey) => void): () => void {
  ownershipListeners.add(listener);
  return () => { ownershipListeners.delete(listener); };
}
const projects = new SvelteMap<string, BackendKey>();
// The id families that are neither thread nor project and cannot be
// resolved through one: a workflow item belongs to a project the caller
// may never have listed, and a terminal is a live
// process on one machine. ./methodFamilies.ts names which methods take each.
const workflowItems = new Map<string, BackendKey>();
// Optional project ownership for workflow items learned from full WorkItem /
// WorkflowItemDetail rows, so permanent project deletion drops their hints.
const workflowItemProjects = new Map<string, string>();
// A terminal lives as long as its process: its entry goes when its backend
// reports the exit, starts a new launch, or is detached (../stores/events.ts).
// A dropped connection ends no terminal.
const terminals = new Map<string, BackendKey>();
// A thread group belongs to one project and so to one machine, but the
// group RPCs name the GROUP: resolved here rather than through the
// project because a group id arrives in the sidebar list before any
// caller has reason to look its project up.
const threadGroups = new Map<string, BackendKey>();

/** The backend that owns `threadId`, or undefined when unknown. */
export function threadBackend(threadId: string): BackendKey | undefined {
  return threads.get(threadId)?.backend;
}

/** Every thread currently attributed to `backendId`, in no particular order. */
export function threadIdsForBackend(backendId: BackendKey): string[] {
  const owned: string[] = [];
  for (const [id, owner] of threads) if (owner.backend === backendId) owned.push(id);
  return owned;
}

/** Read-only hints cannot displace a verified move or resolve conflicting owners. */
export function resolveThreadBackend(threadId: string): BackendKey | undefined {
  const owner = threads.get(threadId);
  if (owner?.rivals) throw new Error('Two computers claim this conversation. Reconnect them to verify its owner before continuing.');
  return owner?.backend;
}

/** Thread-scoped runtime frames from a retired owner cannot alter live state. */
export function currentThreadEvent(threadId: string, backend: BackendKey): boolean {
  const owner = threads.get(threadId);
  return !owner || (!owner.rivals && owner.backend === backend);
}

export function validOwnershipEpoch(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

/** Whether a catalog row still belongs to the newest known ownership. */
export function currentThreadRow(row: { id: string; ownershipEpoch?: number }, backend?: BackendKey): boolean {
  const owner = threads.get(row.id);
  return !owner || (!owner.rivals && (backend === undefined || owner.backend === backend) && (owner.epoch ?? 0) === (row.ownershipEpoch ?? 0));
}

/** The backend that owns `projectId`, or undefined when unknown. */
export function projectBackend(projectId: string): BackendKey | undefined {
  return projects.get(projectId);
}

/** The backend that owns `itemId` (a workflow item), or undefined. */
export function workflowItemBackend(itemId: string): BackendKey | undefined {
  return workflowItems.get(itemId);
}

/** The backend running `terminalId`, or undefined. */
export function terminalBackend(terminalId: string): BackendKey | undefined {
  return terminals.get(terminalId);
}

export function noteThread(threadId: string, backendId: BackendKey, epoch?: unknown): boolean {
  if (threadId === '' || (epoch !== undefined && !validOwnershipEpoch(epoch))) return false;
  const previous = threads.get(threadId);
  if (previous) {
    // Patches and search references are hints. They never move an indexed id.
    if (epoch === undefined) return previous.backend === backendId && !previous.rivals;
    if (previous.epoch !== undefined) {
      if (epoch < previous.epoch) return false;
      if (epoch === previous.epoch) {
        if (previous.backend === backendId) return !previous.rivals;
        if (!previous.rivals?.includes(backendId)) {
          const contested = { ...previous, rivals: [...previous.rivals ?? [], backendId] };
          threads.set(threadId, contested);
          invalidateMetadataClaim(threadId, contested);
        }
        return false;
      }
    }
  }
  const current = { backend: backendId, epoch };
  threads.set(threadId, current);
  if ((epoch ?? 0) > 0 || (previous && previous.backend !== backendId)) invalidateMetadataClaim(threadId, current);
  if (previous && (previous.backend !== backendId || (previous.epoch ?? 0) !== (epoch ?? 0))) {
    for (const listener of ownershipListeners) listener(threadId, previous.backend);
  }
  return true;
}

export function noteProject(projectId: string, backendId: BackendKey): void {
  if (projectId === '') return;
  projects.set(projectId, backendId);
}

export function noteWorkflowItem(itemId: string, backendId: BackendKey, projectId?: string): void {
  if (itemId === '') return;
  workflowItems.set(itemId, backendId);
  if (projectId) workflowItemProjects.set(itemId, projectId);
}

/** Workflow item ids currently known to belong to `projectId`. */
export function workflowItemIdsForProject(projectId: string): string[] {
  if (projectId === '') return [];
  const owned: string[] = [];
  for (const [itemId, ownerProject] of workflowItemProjects) {
    if (ownerProject === projectId) owned.push(itemId);
  }
  return owned;
}

/** Forget routing hints for every workflow item known to belong to `projectId`. */
export function forgetProjectWorkflowItems(projectId: string): string[] {
  const owned = workflowItemIdsForProject(projectId);
  for (const itemId of owned) {
    workflowItems.delete(itemId);
    workflowItemProjects.delete(itemId);
    for (const pending of metadataReads.values()) {
      for (const read of pending) read.deletedWorkflowItems.add(itemId);
    }
  }
  return owned;
}

export function noteTerminal(terminalId: string, backendId: BackendKey): void {
  if (terminalId === '') return;
  terminals.set(terminalId, backendId);
}

/** Forget `terminalId` once `backendId`, the backend running it, reports it exited. */
export function forgetTerminal(terminalId: string, backendId: BackendKey): void {
  if (terminals.get(terminalId) === backendId) terminals.delete(terminalId);
}

/** Forget every terminal `backendId` was running, once it has restarted. */
export function forgetBackendTerminals(backendId: BackendKey): void {
  takeOwned(terminals, backendId);
}

/** The backend that owns thread group `groupId`, or undefined when unknown. */
export function threadGroupBackend(groupId: string): BackendKey | undefined {
  return threadGroups.get(groupId);
}

export function noteThreadGroup(groupId: string, backendId: BackendKey): void {
  if (groupId === '') return;
  threadGroups.set(groupId, backendId);
}

export function forgetThreadGroup(groupId: string): void {
  threadGroups.delete(groupId);
}

export function forgetThread(threadId: string): void {
  threads.delete(threadId);
}

export function forgetProject(projectId: string): void {
  projects.delete(projectId);
  for (const pending of metadataReads.values()) {
    for (const read of pending) read.deletedProjects.add(projectId);
  }
}

/**
 * Every entity id a backend owned, as detaching it drops them.
 *
 * The three named sets are the ones a ROW STORE holds
 * (`stores/threads.svelte.ts`, `stores/projects.svelte.ts`,
 * `stores/threadGroups.svelte.ts`); the rest have no store to tell.
 */
export interface ForgottenEntities {
  readonly threadIds: readonly string[];
  readonly projectIds: readonly string[];
  readonly threadGroupIds: readonly string[];
  readonly workflowItemIds: readonly string[];
}

/**
 * Drop every entity a backend owned, and ANSWER with what went.
 *
 * The answer is not a convenience: it is the only ordering-free way for a
 * row store to learn which rows to drop. A listener that asked the index
 * itself would have to run before this call, and "before" is exactly the
 * kind of ordering that is correct on the machine it was written on and
 * wrong on the next one. `./backends.ts` hands this value to
 * `onBackendDetached`, so the payload IS the fact and nothing has to be
 * sequenced against it.
 *
 * Every map is swept, including the ones no store mirrors: a leftover
 * entry would resolve a terminal to a machine this client no longer holds
 * a socket to.
 */
export function forgetBackendEntities(backendId: BackendKey): ForgottenEntities {
  for (const read of metadataReads.get(backendId) ?? []) read.detached = true;
  metadataReads.delete(backendId);
  const threadIds: string[] = [];
  const handedOver: string[] = [];
  for (const [id, owner] of threads) {
    if (owner.backend !== backendId && !owner.rivals?.includes(backendId)) continue;
    // A contested thread stays with the claimants that remain.
    const claimants = [owner.backend, ...owner.rivals ?? []].filter((backend) => backend !== backendId);
    if (claimants.length === 0) {
      threadIds.push(id);
      threads.delete(id);
      continue;
    }
    const [backend, ...rivals] = claimants;
    const remaining: ThreadOwner = { backend, epoch: owner.epoch, rivals: rivals.length > 0 ? rivals : undefined };
    threads.set(id, remaining);
    invalidateMetadataClaim(id, remaining);
    if (backend !== owner.backend) handedOver.push(id);
  }
  // A thread handed to its remaining claimant reroutes like a move.
  for (const id of handedOver) {
    for (const listener of ownershipListeners) listener(id, backendId);
  }
  const projectIds = takeOwned(projects, backendId);
  const threadGroupIds = takeOwned(threadGroups, backendId);
  const workflowItemIds = takeOwned(workflowItems, backendId);
  for (const itemId of workflowItemIds) workflowItemProjects.delete(itemId);
  takeOwned(terminals, backendId);
  return { threadIds, projectIds, threadGroupIds, workflowItemIds };
}

// Delete every entry `backendId` owns and answer with their ids. One pass,
// and the ids are collected before the deletes so the iteration is not
// asked to survive its own mutation.
function takeOwned(map: Map<string, BackendKey>, backendId: BackendKey): string[] {
  const owned: string[] = [];
  for (const [id, owner] of map) {
    if (owner === backendId) owned.push(id);
  }
  for (const id of owned) map.delete(id);
  return owned;
}

// ---------------------------------------------------------------------------
// Population from typed RPC results
// ---------------------------------------------------------------------------

// Explicit result contracts: learn ownership before resolving the RPC, so an
// immediate follow-up never depends on a sidebar event arriving first. Do not
// infer ownership from arbitrary payloads that happen to contain an `id`.
// entityIndex.test.ts checks these contracts against every generated Thread /
// Project result, including producers added later.
const SINGLE_ENTITY_BY_METHOD: Readonly<Record<number, 'thread' | 'project'>> = {
  2367642633: 'thread', // AttachThreadWorktree
  347935562: 'thread', // ClearThreadTicket
  3231487239: 'thread', // CreateAssistant
  969543070: 'project', // CreateProject
  617214578: 'project', // CreateProjectCheckout
  2745242207: 'project', // RefreshProjectIdentity
  2579322833: 'thread', // CreateThread
  2246569884: 'thread', // ForkSideChat
  4063914461: 'thread', // ForkThread
  3977213964: 'thread', // ForkThreadFromMessage
  1098302047: 'thread', // GetThread
  1748405812: 'thread', // PinThread
  2870364785: 'thread', // PrepareThreadWorktree
  4079123887: 'thread', // PromoteScratchThread
  3728890856: 'project', // RenameProject
  2317109106: 'thread', // SendDiffReviewComments
  2605216420: 'thread', // SendPRDiffReviewComments
  3632185196: 'thread', // SendMessageWithOptions
  1407159655: 'thread', // SendPlanRevisionComments
  3112222989: 'thread', // SetThreadPinGroup
  913920043: 'thread', // SetThreadTicket
  4173453878: 'thread', // StartNextAssistantThread
  3009548683: 'thread', // StartTerminal
  2291054583: 'thread', // StartTicketThread
  1584226996: 'thread', // StartTicketsThread
  3031630647: 'thread', // StartTrackerDashboardThread
  3897387725: 'thread', // SwitchThread
  2561521885: 'project', // UnarchiveProject
  3655125512: 'thread', // UnarchiveThread
  3175043037: 'thread', // UnpinThread
  2740159002: 'thread', // SetThreadContext
  2456875639: 'thread', // UpdateThreadContextWindow
  4175109385: 'thread', // UpdateThreadFastMode
  3609479719: 'thread', // UpdateThreadMode
  3140398729: 'thread', // UpdateThreadModelSelection
  892204206: 'thread', // UpdateThreadReasoningEffort
  325190827: 'thread', // UpdateThreadRuntimeMode
  3875142865: 'thread', // UpdateThreadWorkspace
  1236472344: 'thread', // WorkflowDiscussPR
  1172404443: 'thread', // WorkflowSendPRReviewCommentsToThread
};

const ROW_ENTITY_BY_METHOD: Readonly<Record<number, 'thread' | 'project'>> = {
  1090132042: 'thread', // ListThreads
  2451527188: 'thread', // ListArchivedThreads
  1726279585: 'thread', // MarkThreadsRead
  2721360259: 'project', // ListProjects
  2514763466: 'thread', // SetThreadGroup
  2294583674: 'thread', // SetThreadPlacement
  1230945765: 'thread', // ThreadsForTicket
  2929723500: 'thread', // UpdateThreadBranch
};

/**
 * The `all` methods whose rows POINT AT a thread rather than being one.
 * A search hit carries `threadId`, and it is the only place a client
 * learns which machine holds a thread it has never listed — the archive
 * and the search reach further back than the sidebar does.
 */
const ROW_THREAD_REF_BY_METHOD: Readonly<Record<number, string>> = {
  3644945077: 'threadId', // SearchThreadMessages
};

/** Record declared result ownership before returning to the caller. Fan-out
 * calls pass each computer's share before merging loses its origin. */
export function noteRowsFromCall(
  methodId: number,
  result: unknown,
  backendId: BackendKey,
  skipDeletedProjects?: ReadonlySet<string>,
  skipDeletedWorkflowItems?: ReadonlySet<string>,
): void {
  if (methodId === SYNC_THREADS_CATALOG_ID && result && typeof result === 'object') {
    const synced = (result as { threads?: unknown }).threads;
    if (Array.isArray(synced)) noteThreadRows(synced, backendId);
  }
  const single = SINGLE_ENTITY_BY_METHOD[methodId];
  const kind = single ?? ROW_ENTITY_BY_METHOD[methodId];
  const rows = single ? [result] : result;
  if (kind !== undefined && Array.isArray(rows)) {
    if (kind === 'thread') noteThreadRows(rows, backendId);
    else noteProjectRows(rows, backendId, skipDeletedProjects);
  }
  const ref = ROW_THREAD_REF_BY_METHOD[methodId];
  if (ref !== undefined && Array.isArray(result)) {
    for (const row of result) {
      const id = (row as Record<string, unknown> | null)?.[ref];
      if (typeof id === 'string' && id !== '') noteThread(id, backendId, (row as Record<string, unknown>).ownershipEpoch);
    }
  }
  noteFamilyRowsFromCall(methodId, result, backendId, skipDeletedProjects, skipDeletedWorkflowItems);
}

/**
 * Which family the rows a method ANSWERS with belong to, and how to read
 * their id. The other half of `methodFamilies.ts`'s routing table: a
 * family id can only route once something has told the index where it
 * lives, and the only place that is knowable is the call that listed or
 * minted it. It lives HERE rather than beside that table so the import
 * runs one way — `methodFamilies` reads this module, never the reverse.
 *
 * Keyed by method, never sniffed from the row's shape — the same rule
 * `entityIndex.ts` states, and for the same reason: `id` on an unrelated
 * payload would silently index the wrong thing, and being wrong here sends
 * somebody's cancel to another machine.
 */
interface ResultFamily {
  readonly family: IdFamily;
  /** The row property carrying the id. */
  readonly key: string;
  /** True when the method answers one row rather than a list. */
  readonly single?: boolean;
}

const WORKFLOW_DISCUSS_PR_ID = 1236472344;
const WORKFLOW_SEND_PR_REVIEW_COMMENTS_ID = 1172404443;
const WORKFLOW_GET_ITEM_ID = 70120675;
const WORKFLOW_GET_RUN_MAP_ID = 4156752389;

const RESULT_FAMILIES: Readonly<Record<number, ResultFamily>> = {
  1009082601: { family: 'workflowItem', key: 'id', single: true }, // WorkflowStartRun
  1931806823: { family: 'workflowItem', key: 'id', single: true }, // WorkflowBindThread
  2006703348: { family: 'workflowItem', key: 'id', single: true }, // WorkflowUnbindThread
  2247958725: { family: 'terminal', key: 'terminalID', single: true }, // OpenTerminal
  2445206506: { family: 'terminal', key: 'terminalID' }, // ListTerminals
  3037887964: { family: 'workflowItem', key: 'id' }, // WorkflowListItems
  3613211765: { family: 'workflowItem', key: 'id' }, // WorkflowListUnresolvedItems
  1478438024: { family: 'threadGroup', key: 'id', single: true }, // CreateThreadGroup
  2176447381: { family: 'threadGroup', key: 'id' }, // ListThreadGroups
};

/** Method IDs whose responses `noteFamilyRowsFromCall` indexes (checked against `METHOD_ROUTES` in tests). */
export const INDEXED_RESULT_METHOD_IDS: readonly number[] = [
  ...Object.keys(RESULT_FAMILIES).map(Number),
  WORKFLOW_DISCUSS_PR_ID,
  WORKFLOW_SEND_PR_REVIEW_COMMENTS_ID,
  WORKFLOW_GET_ITEM_ID,
  WORKFLOW_GET_RUN_MAP_ID,
];

const FAMILY_NOTERS: Readonly<Record<IdFamily, (id: string, backendId: BackendKey) => void>> = {
  project: noteProject,
  workflowItem: noteWorkflowItem,
  terminal: noteTerminal,
  // A subscription id names no computer: every caller pins the one that
  // minted it, so none is recorded.
  subscription: () => {},
  // Nor does a tracker connection id: every caller pins the computer whose
  // answer named it.
  trackerConnection: () => {},
  threadGroup: noteThreadGroup,
  // A thread list names threads, which the thread registry already
  // notes; no call answers with one.
  threadList: () => {},
};

/**
 * Record the ids a call answered with for families that have no row in any
 * fan-out list (`RESULT_FAMILIES` and the workflow detail handlers below).
 * Workflow items and terminals are learned from the calls that list or open them.
 */
export function noteFamilyRowsFromCall(
  methodId: number,
  result: unknown,
  backendId: BackendKey,
  skipDeletedProjects?: ReadonlySet<string>,
  skipDeletedWorkflowItems?: ReadonlySet<string>,
): void {
  if (methodId === WORKFLOW_DISCUSS_PR_ID || methodId === WORKFLOW_SEND_PR_REVIEW_COMMENTS_ID) {
    const row = result as { id?: string; ownershipEpoch?: number } | null;
    if (row?.id) noteThread(row.id, backendId, row.ownershipEpoch ?? 0);
  }
  // These reads name threads excluded from the ordinary sidebar catalog.
  // Only declared metadata fields teach ownership; outputs and artifacts
  // may contain arbitrary user data and must never be traversed for IDs.
  if (methodId === WORKFLOW_GET_ITEM_ID && result && typeof result === 'object') {
    const detail = result as WorkflowItemDetail;
    const projectId = detail.item?.projectId;
    if ((projectId && skipDeletedProjects?.has(projectId)) || (detail.item?.id && skipDeletedWorkflowItems?.has(detail.item.id))) return;
    if (detail.item?.id) noteWorkflowItem(detail.item.id, backendId, projectId);
    if (projectId) noteProject(projectId, backendId);
    if (detail.item?.triageThreadId) noteThread(detail.item.triageThreadId, backendId);
    noteWorkflowThreads(detail, backendId);
  } else if (methodId === WORKFLOW_GET_RUN_MAP_ID && result && typeof result === 'object') {
    const view = result as WorkflowRunMapView;
    const projectId = view.rootItemId ? workflowItemProjects.get(view.rootItemId) : undefined;
    if ((projectId && skipDeletedProjects?.has(projectId)) || (view.rootItemId && skipDeletedWorkflowItems?.has(view.rootItemId))) return;
    for (const run of view.runs ?? []) {
      if (run.itemId && skipDeletedWorkflowItems?.has(run.itemId)) continue;
      if (run.itemId) noteWorkflowItem(run.itemId, backendId, projectId);
      noteWorkflowThreads(run, backendId);
    }
  }
  const spec = RESULT_FAMILIES[methodId];
  if (spec === undefined || result === null || typeof result !== 'object') return;
  const noteRow = (row: unknown): void => {
    if (row === null || typeof row !== 'object') return;
    const rec = row as Record<string, unknown>;
    const id = rec[spec.key];
    if (typeof id !== 'string' || id === '') return;
    if (spec.family === 'workflowItem') {
      const projectId = typeof rec.projectId === 'string' && rec.projectId !== '' ? rec.projectId : undefined;
      if (projectId && skipDeletedProjects?.has(projectId)) return;
      noteWorkflowItem(id, backendId, projectId);
      return;
    }
    FAMILY_NOTERS[spec.family](id, backendId);
  };
  if (spec.single) {
    noteRow(result);
    return;
  }
  if (!Array.isArray(result)) return;
  for (const row of result) noteRow(row);
}

function noteWorkflowThreads(row: { phases?: { threadId?: string }[]; units?: { threadId?: string }[] }, backend: BackendKey): void {
  for (const phase of row.phases ?? []) if (phase.threadId) noteThread(phase.threadId, backend);
  for (const unit of row.units ?? []) if (unit.threadId) noteThread(unit.threadId, backend);
}

/** Record a batch of thread rows from one backend's share of a list call. */
function noteThreadRows(rows: readonly unknown[], backendId: BackendKey): void {
  for (const row of rows) {
    const record = row as { id?: unknown; ownershipEpoch?: unknown };
    const id = record?.id;
    if (typeof id === 'string' && id !== '') noteThread(id, backendId, record.ownershipEpoch ?? 0);
  }
}

/**
 * Record a batch of project rows. Accepts both shapes the app carries: a
 * bare `Project` and the `ProjectWithCounts` wrapper the sidebar list
 * answers with.
 */
function noteProjectRows(
  rows: readonly unknown[],
  backendId: BackendKey,
  skipDeletedProjects?: ReadonlySet<string>,
): void {
  for (const row of rows) {
    const record = row as { id?: unknown; project?: { id?: unknown } };
    const id = typeof record?.project?.id === 'string' ? record.project.id : record?.id;
    if (typeof id === 'string' && id !== '' && !skipDeletedProjects?.has(id)) projects.set(id, backendId);
  }
}

/** Test seam: forget everything. Every map, so one case cannot leak a
 *  group or a terminal into the next. */
export function __resetEntityIndexForTest(): void {
  metadataReads.clear();
  threads.clear();
  projects.clear();
  workflowItems.clear();
  workflowItemProjects.clear();
  terminals.clear();
  threadGroups.clear();
}

/**
 * The home backend's id, re-exported so a caller that has an origin stamp
 * and needs a fallback does not have to import two modules to say
 * "wherever this came from, or mine".
 */
export { HOME_BACKEND };
