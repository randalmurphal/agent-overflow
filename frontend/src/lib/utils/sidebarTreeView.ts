// Sidebar thread tree: the VIEW half. Everything between a built tree and the
// rows the sidebar renders — the flatten, the preview cut and its reveal step,
// the status rollup and the render-content identity cutoffs. The BUILD half
// (node shapes, the comparator, the builder) is `sidebarTree.ts`; this file
// imports from it and never the other way round.
//
// Pure logic, no Svelte / DOM imports — table-drivable from unit tests.

import type { Thread, ThreadLiveStatus } from '../types/models';
import {
  lastKnownThreadStatusPill,
  resolveEffectiveThreadStatus,
  resolveThreadStatusPill,
  threadWaitsOnYou,
  type ThreadStatusPill,
} from './threadStatusPill';
import { isHiddenThreadMode } from './threadModes';
import {
  getStatusSortGroup,
  sidebarNodeSection,
  sidebarPinGroup,
  sidebarTreeNodeId,
  displayStatusOutranks,
  type BuildSidebarThreadTreeInput,
  type SidebarTreeNode,
  type ThreadStatusSortGroup,
} from './sidebarTree';
import { THREAD_PREVIEW_LIMIT } from './sidebarThreadLimits';

interface SidebarVisibleNodePlacement {
  /**
   * True on the first top-level row of a section (groups, front burner,
   * back burner, unpinned) when an earlier section has rows: the renderer
   * draws the section divider above it.
   */
  startsSection: boolean;
  /**
   * The group this row RENDERS INSIDE, or null at the top level (a group's
   * own row included). It is the drop-target identity for the member-row
   * wrapper: the tree knows which group it walked through, where a row's
   * `groupId` field is unverified against what is actually on screen.
   */
  ownerGroupId: string | null;
}

export type SidebarTreeVisibleNode = SidebarTreeNode & SidebarVisibleNodePlacement;

/**
 * The footer under an expanded group whose members were cut: "Show N More"
 * and "Show Less", the same controls a project's list ends with.
 */
export interface SidebarGroupMoreRow {
  kind: 'group-more';
  groupId: string;
  /** Members behind the cut. */
  hiddenCount: number;
  /** The most important status among the hidden members. */
  hiddenStatus: SidebarStatusRollup | null;
  canShowLess: boolean;
}

/** A row the sidebar renders: a tree node, or a group's show-more footer. */
export type SidebarTreeVisibleRow = SidebarTreeVisibleNode | SidebarGroupMoreRow;

/** Each-block key; a footer's key cannot collide with a node id. */
export function sidebarVisibleRowKey(row: SidebarTreeVisibleRow): string {
  return row.kind === 'group-more' ? `${row.groupId}:more` : sidebarTreeNodeId(row);
}

export interface FlattenSidebarThreadTreeInput {
  nodes: readonly SidebarTreeNode[];
  /**
   * Groups default to EXPANDED, so this holds the ids the user explicitly
   * collapsed: a group the user just made must show what is in it.
   */
  collapsedGroupIds?: ReadonlySet<string>;
  /** A collapsed group shows only this member directly beneath it. */
  activeThreadId?: string | null;
  /** Threads mounted in any pane; a group's preview cut never hides these. */
  openThreadIds: ReadonlySet<string>;
  /** An expanded group's preview limit, by group id. */
  groupVisibleLimit: (groupId: string) => number;
}

/**
 * flattenSidebarThreadTree — emit each top-level row, followed by a group's
 * members when it is expanded, or only its focused member when collapsed.
 *
 * An expanded group's members take the project's preview cut
 * (`previewSidebarThreads`) against the group's own limit, and a
 * `group-more` footer follows the last member when the cut hid any or the
 * group can be shown less.
 */
export function flattenSidebarThreadTree(
  input: FlattenSidebarThreadTreeInput,
): SidebarTreeVisibleRow[] {
  const visibleNodes: SidebarTreeVisibleRow[] = [];
  const collapsedGroupIds = input.collapsedGroupIds;

  // The top level arrives sorted, so each section is one contiguous run.
  // Drafts sit above every section and never open one.
  let previousSection: ReturnType<typeof sidebarNodeSection> = null;
  for (const node of input.nodes) {
    const section = sidebarNodeSection(node);
    const startsSection = section !== null && previousSection !== null && section !== previousSection;
    if (section !== null) previousSection = section;
    visibleNodes.push({ ...node, startsSection, ownerGroupId: null });
    if (node.kind === 'thread') continue;
    const groupId = node.group.id;
    const collapsed = collapsedGroupIds !== undefined && collapsedGroupIds.has(groupId);
    if (collapsed) {
      for (const member of node.children) {
        if (member.thread.id !== input.activeThreadId) continue;
        visibleNodes.push({ ...member, startsSection: false, ownerGroupId: groupId });
      }
      continue;
    }
    const cut = previewSidebarThreads({
      nodes: node.children,
      openThreadIds: input.openThreadIds,
      limit: input.groupVisibleLimit(groupId),
    });
    for (const member of cut.visibleNodes) visibleNodes.push({ ...member, startsSection: false, ownerGroupId: groupId });
    if (cut.hiddenNodes.length > 0 || cut.canShowLess) {
      visibleNodes.push({
        kind: 'group-more',
        groupId,
        hiddenCount: cut.hiddenNodes.length,
        hiddenStatus: rollupDisplayStatus(cut.hiddenNodes),
        canShowLess: cut.canShowLess,
      });
    }
  }
  return visibleNodes;
}

/**
 * Content equality for status pills. Pills are minted fresh on every
 * tree build, so the identity cutoffs below must compare fields, not
 * references.
 */
export function sameThreadStatusPill(
  a: ThreadStatusPill | null,
  b: ThreadStatusPill | null,
): boolean {
  if (a === b) return true;
  if (a === null || b === null) return false;
  return a.label === b.label
    && a.dotClass === b.dotClass
    && a.ringClass === b.ringClass
    && a.pulse === b.pulse
    && a.glowClass === b.glowClass;
}

function sameStatusRollup(
  a: SidebarStatusRollup | null,
  b: SidebarStatusRollup | null,
): boolean {
  if (a === b) return true;
  if (a === null || b === null) return false;
  return a.liveStatus === b.liveStatus && sameThreadStatusPill(a.pill, b.pill);
}

/**
 * Render-content equality for the flattened sidebar list. The
 * SidebarTreeList derived returns its PREVIOUS array when this holds,
 * so svelte's derived cutoff stops the animated each-block from
 * reconciling — and the FLIP measure pass (getBoundingClientRect per
 * visible row, a forced layout mid-flush) only runs when membership,
 * order, or a row's rendered fields actually changed. latestActivityAt
 * is deliberately NOT compared: it moves on every streaming beat, it is
 * sort input rather than render input, and comparing it would defeat
 * the cutoff.
 */
export function sameSidebarVisibleRows(
  a: readonly SidebarTreeVisibleRow[],
  b: readonly SidebarTreeVisibleRow[],
): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    const x = a[i];
    const y = b[i];
    if (x.kind === 'group-more' || y.kind === 'group-more') {
      if (x.kind !== 'group-more' || y.kind !== 'group-more') return false;
      if (x.groupId !== y.groupId || x.hiddenCount !== y.hiddenCount) return false;
      if (x.canShowLess !== y.canShowLess) return false;
      if (!sameStatusRollup(x.hiddenStatus, y.hiddenStatus)) return false;
      continue;
    }
    if (x.kind !== y.kind) return false;
    if (x.startsSection !== y.startsSection) return false;
    if (x.ownerGroupId !== y.ownerGroupId) return false;
    if (x.kind === 'thread' && y.kind === 'thread') {
      if (x.thread !== y.thread) return false;
    }
    if (x.kind === 'group' && y.kind === 'group') {
      if (x.group !== y.group) return false;
      // A collapsed group renders its MEMBER COUNT, and its members are
      // not in this array to be compared — so the count is render input
      // here even though a thread node's child count is not.
      if (x.children.length !== y.children.length) return false;
    }
    if (x.depth !== y.depth) return false;
    if (x.ownLiveStatus !== y.ownLiveStatus || x.displayLiveStatus !== y.displayLiveStatus) return false;
    if (!sameThreadStatusPill(x.ownStatus, y.ownStatus)) return false;
    if (!sameThreadStatusPill(x.displayStatus, y.displayStatus)) return false;
  }
  return true;
}

/** An open thread, or a group holding one, stays above the preview cut. */
function nodeHoldsOpenThread(
  node: SidebarTreeNode,
  openThreadIds: ReadonlySet<string>,
): boolean {
  if (node.kind === 'thread') return openThreadIds.has(node.thread.id);
  return node.children.some((member) => openThreadIds.has(member.thread.id));
}

export interface PreviewThreadsResult {
  visibleNodes: SidebarTreeNode[];
  hiddenNodes: SidebarTreeNode[];
  /** The list was revealed past the default preview and is longer than it. */
  canShowLess: boolean;
}

/**
 * Slice a sorted top-level node list into a preview window. A thread that
 * is open in a pane never hides behind the cut: any that land in the tail
 * float back into view after the head, in tail order. Groups and
 * pinned rows from both burners sort above the unpinned section, count
 * toward the limit and always stay visible, even when their count exceeds
 * it. Drafts stay visible outside the limit.
 *
 * A group takes one slot. Its members take none.
 *
 * The same cut applies to a project's top level and to an expanded
 * group's members, each against its own limit.
 */
export function previewSidebarThreads(input: {
  nodes: readonly SidebarTreeNode[];
  /** Threads mounted in any pane; the cut never hides these. */
  openThreadIds: ReadonlySet<string>;
  limit?: number;
}): PreviewThreadsResult {
  const limit = input.limit ?? THREAD_PREVIEW_LIMIT;

  // Drafts, groups and pins all render outside the truncated unpinned
  // tail, in the order compareTreeNodes gives them.
  const drafts: SidebarTreeNode[] = [];
  const pinned: SidebarTreeNode[] = [];
  const rest: SidebarTreeNode[] = [];
  for (const node of input.nodes) {
    const section = sidebarNodeSection(node);
    if (section === null) drafts.push(node);
    else if (section === 'unpinned') rest.push(node);
    else pinned.push(node);
  }

  const canShowLess = limit > THREAD_PREVIEW_LIMIT && input.nodes.length > THREAD_PREVIEW_LIMIT;
  const unpinnedLimit = Math.max(0, limit - pinned.length);
  const head = rest.slice(0, unpinnedLimit);
  const tail = rest.slice(unpinnedLimit);

  if (tail.length === 0) {
    return { visibleNodes: [...drafts, ...pinned, ...head], hiddenNodes: [], canShowLess };
  }

  // Open threads in the tail float back into view, in tail order; the rest
  // of the tail stays hidden. An open thread already in drafts / pinned /
  // head is visible as-is.
  const floated: SidebarTreeNode[] = [];
  const hidden: SidebarTreeNode[] = [];
  for (const node of tail) {
    if (nodeHoldsOpenThread(node, input.openThreadIds)) floated.push(node);
    else hidden.push(node);
  }
  return {
    visibleNodes: [...drafts, ...pinned, ...head, ...floated],
    hiddenNodes: hidden,
    canShowLess,
  };
}

export function nextSidebarThreadRevealLimit(input: {
  nodes: readonly SidebarTreeNode[];
  openThreadIds: ReadonlySet<string>;
  currentLimit: number;
  revealCount: number;
}): number {
  const currentPreview = previewSidebarThreads({
    nodes: input.nodes,
    openThreadIds: input.openThreadIds,
    limit: input.currentLimit,
  });
  const targetHiddenCount = Math.max(0, currentPreview.hiddenNodes.length - input.revealCount);
  let nextLimit = input.currentLimit;
  let nextPreview = currentPreview;

  while (nextPreview.hiddenNodes.length > targetHiddenCount) {
    nextLimit += 1;
    nextPreview = previewSidebarThreads({
      nodes: input.nodes,
      openThreadIds: input.openThreadIds,
      limit: nextLimit,
    });
  }

  return nextLimit;
}

export interface SidebarStatusRollup {
  liveStatus: ThreadLiveStatus;
  pill: ThreadStatusPill;
}

export interface SidebarRailSignals {
  /** Threads waiting on the user plus their blocked workers. */
  needYou: number;
  /** Top status rollup over everything not counted in `needYou`. */
  activity: SidebarStatusRollup | null;
}

/**
 * Roll up the most important display status across a list of nodes, ranked
 * as a group row ranks its members (displayStatusOutranks), so an unread
 * hidden row shows its dot: the "Show more" hidden-status dot of a project
 * or group, and the per-project status dot when the project is collapsed.
 */
export function rollupDisplayStatus(
  nodes: readonly SidebarTreeNode[],
): SidebarStatusRollup | null {
  let best: SidebarTreeNode | null = null;
  let bestPill: ThreadStatusPill | null = null;
  for (const node of nodes) {
    if (node.displayStatus === null) continue;
    if (best === null || displayStatusOutranks(node, best)) {
      best = node;
      bestPill = node.displayStatus;
    }
  }
  if (best === null || bestPill === null) return null;
  return { liveStatus: best.displayLiveStatus, pill: bestPill };
}

/**
 * Matches `compareTreeNodes` for two thread rows that share the same
 * `(sortGroup, displayLiveStatus)` rank (for example an idle unread thread
 * vs an idle attention-flagged thread, which carry different dot colors).
 */
function threadOutranksOnRollupTie(candidate: Thread, best: Thread): boolean {
  const candidateDraft = candidate.isDraft === true;
  const bestDraft = best.isDraft === true;
  if (candidateDraft !== bestDraft) return candidateDraft;
  if (candidateDraft) {
    if (candidate.createdAt !== best.createdAt) return candidate.createdAt > best.createdAt;
    return candidate.id > best.id;
  }
  const candidatePin = sidebarPinGroup(candidate);
  const bestPin = sidebarPinGroup(best);
  if (candidatePin !== bestPin) {
    if (candidatePin === null) return false;
    if (bestPin === null) return true;
    return candidatePin === 'front';
  }
  const candidateActivity = candidate.updatedAt ?? 0;
  const bestActivity = best.updatedAt ?? 0;
  if (candidateActivity !== bestActivity) return candidateActivity > bestActivity;
  return candidate.id > best.id;
}

type ProjectRollupInput = Pick<
  BuildSidebarThreadTreeInput,
  'threads' | 'statusOf' | 'liveStatusOf' | 'waitingOnOf' | 'unreachableMachineOf'
>;

interface RailNeedYouSplit {
  workerNeedYouOf: (threadId: string) => number;
  workerNeedYouIdsOf?: (threadId: string) => readonly string[];
}

function rollupThreadsInternal(
  input: ProjectRollupInput,
  splitNeedYou: RailNeedYouSplit | null,
): SidebarRailSignals {
  const waitingIds = splitNeedYou !== null ? new Set<string>() : null;
  let legacyScalarNeedYou = 0;
  let bestThread: Thread | null = null;
  let bestSortGroup: ThreadStatusSortGroup | null = null;
  let bestLiveStatus: ThreadLiveStatus = 'idle';
  let bestPill: ThreadStatusPill | null = null;
  for (const thread of input.threads) {
    if (isHiddenThreadMode(thread.mode)) continue;
    const ownLiveStatus = input.statusOf
      ? input.statusOf(thread)
      : resolveEffectiveThreadStatus(thread, input.liveStatusOf?.(thread.id) ?? 'idle');
    const unreachableMachine = input.unreachableMachineOf?.(thread) ?? null;
    if (splitNeedYou !== null && unreachableMachine === null) {
      const waits = threadWaitsOnYou(thread, ownLiveStatus);
      if (waits) waitingIds!.add(thread.id);
      const workerIds = splitNeedYou.workerNeedYouIdsOf?.(thread.id);
      if (workerIds && workerIds.length > 0) {
        for (const id of workerIds) waitingIds!.add(id);
      } else {
        legacyScalarNeedYou += Math.max(0, splitNeedYou.workerNeedYouOf(thread.id));
      }
      if (waits) continue;
    }
    const resolvedPill = resolveThreadStatusPill(thread, ownLiveStatus, input.waitingOnOf?.(thread.id));
    const ownPill = unreachableMachine !== null ? lastKnownThreadStatusPill(resolvedPill, unreachableMachine) : resolvedPill;
    if (ownPill === null) continue;
    const sortGroup = getStatusSortGroup(ownLiveStatus, ownPill);
    const takesLead =
      bestSortGroup === null
      || displayStatusOutranks(
        { sortGroup, displayLiveStatus: ownLiveStatus },
        { sortGroup: bestSortGroup, displayLiveStatus: bestLiveStatus },
      )
      || (
        sortGroup === bestSortGroup
        && ownLiveStatus === bestLiveStatus
        && bestThread !== null
        && threadOutranksOnRollupTie(thread, bestThread)
      );
    if (takesLead) {
      bestThread = thread;
      bestSortGroup = sortGroup;
      bestLiveStatus = ownLiveStatus;
      bestPill = ownPill;
    }
  }
  return {
    needYou: (waitingIds?.size ?? 0) + legacyScalarNeedYou,
    activity: bestPill === null ? null : { liveStatus: bestLiveStatus, pill: bestPill },
  };
}

/**
 * Single-pass status rollup directly over a collapsed project's thread list,
 * producing the exact same result as `rollupDisplayStatus(buildSidebarThreadTree(...))`
 * without allocating tree nodes or sorting.
 */
export function rollupProjectThreads(input: ProjectRollupInput): SidebarStatusRollup | null {
  return rollupThreadsInternal(input, null).activity;
}

/**
 * Disjoint rail-tile signals: `needYou` counts reachable waiting threads plus
 * their blocked workers (deduplicated by worker thread id when reported so a
 * standalone or grouped worker in the same project is never counted twice);
 * `activity` rolls up every other thread so a waiting item never masks a
 * running agent or unread completion.
 */
export function rollupRailSignals(
  input: ProjectRollupInput & RailNeedYouSplit,
): SidebarRailSignals {
  return rollupThreadsInternal(input, {
    workerNeedYouOf: input.workerNeedYouOf,
    workerNeedYouIdsOf: input.workerNeedYouIdsOf,
  });
}
