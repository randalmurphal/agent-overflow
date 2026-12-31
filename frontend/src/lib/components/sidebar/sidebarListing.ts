// What the Projects section lists, read from the stores alone.
// ProjectsSection and SidebarTreeList render it. The numbered jumps read it
// while a collapsed sidebar renders no rows.
import type { Thread, ThreadGroup } from '../../types/models';
import type { ThreadPane } from '../../stores/thread.svelte';
import { HOME_BACKEND, type BackendKey } from '../../transport/backendKey';
import { threadGroupBackend } from '../../transport/entityIndex';
import { anyAssistantsOn, hiddenAssistantThread } from '../../stores/assistants.svelte';
import { backendReachable, threadMachine, unreachableThreadMachineName } from '../../stores/attachedBackends.svelte';
import { getProjectSortMode, isSidebarSectionShown, type ProjectSortMode } from '../../stores/sidebar.svelte';
import { catalogTreeListed } from '../../stores/sidebarCatalogs';
import { sidebarBackendVisible, sidebarDeviceFilterActive, sidebarThreadVisible } from '../../stores/sidebarDevices.svelte';
import { sidebarPresentation } from '../../stores/sidebarLayout.svelte';
import { getSidebarJumpThreadIds, SIDEBAR_JUMP_LIMIT } from '../../stores/sidebarThreadOrder';
import { getThreadFilterQuery } from '../../stores/threadFilter.svelte';
import { getThreadGroups } from '../../stores/threadGroups.svelte';
import { getThreadById, getThreadLiveActivityAt, getThreads } from '../../stores/threads.svelte';
import { getEffectiveThreadStatus, getThreadWaitingOn } from '../../stores/threadStatuses.svelte';
import { getThreadWorkerCounts } from '../../stores/threadWorkerSummaries.svelte';
import { buildSidebarThreadTree, sidebarPinGroup, type SidebarTreeNode } from '../../utils/sidebarTree';
import { hasUnread, threadWaitsOnYou } from '../../utils/threadStatusPill';
import { bucketSidebarThreads, type SidebarBuckets } from './sidebarBuckets';
import { buildSidebarEntries, rankOf, sidebarBucketOf, type SidebarEntry } from './sidebarEntries';

/** The search query, trimmed and lowercased; '' for none. */
export function sidebarSearchQuery(): string {
  return getThreadFilterQuery().trim().toLowerCase();
}

/**
 * The listed threads and groups by entry rowKey, filtered by `query`.
 *
 * Every row of a computer's tree is held until the tree lists
 * (catalogTreeListed): its project headers by the entry continuity store,
 * its project threads and groups here. An assistant's row belongs to no
 * project and is not held.
 */
export function listedSidebarBuckets(query: string): SidebarBuckets {
  // Per call: the gate is read once per computer, never cached across reads.
  const listed = new Map<BackendKey, boolean>();
  const listedOn = (backend: BackendKey): boolean => {
    let value = listed.get(backend);
    if (value === undefined) listed.set(backend, value = catalogTreeListed(backend));
    return value;
  };
  return bucketSidebarThreads({
    threads: getThreads(),
    groups: getThreadGroups(),
    query,
    // The rowKey of the project's entry, which neither the filter nor its
    // key moving changes.
    entryOf: sidebarBucketOf,
    threadVisible: (thread) => sidebarThreadVisible(thread) && !hiddenAssistantThread(thread)
      && (!!thread.agentId || listedOn(threadMachine(thread.id, thread.projectId))),
    groupVisible: (group) => listedOn(threadGroupBackend(group.id) ?? HOME_BACKEND),
    filterDevices: sidebarDeviceFilterActive(),
  });
}

/** Whether an entry holds a thread or group the buckets list. */
export function entryHasRows(
  entry: SidebarEntry,
  buckets: Pick<SidebarBuckets, 'threadsByProject' | 'groupsByProject'>,
): boolean {
  // A group whose name matched but whose members are all archived still
  // counts: the row the user searched for is in it.
  return (buckets.threadsByProject.get(entry.rowKey)?.length ?? 0) > 0
    || (buckets.groupsByProject.get(entry.rowKey)?.length ?? 0) > 0;
}

/** Whether a search lists an entry: its name matched, or one of its rows did. */
export function searchListsEntry(
  entry: SidebarEntry,
  buckets: Pick<SidebarBuckets, 'threadsByProject' | 'groupsByProject'>,
  query: string,
): boolean {
  return !query || entry.name.toLowerCase().includes(query) || entryHasRows(entry, buckets);
}

/**
 * The three orders:
 *   - lastActivity: most-recently-touched thread first (sidebar default).
 *   - createdAt: project creation time, newest first.
 *   - manual: user-defined via DnD.
 * Last activity ranks each entry once per sort: a rank scans the members and
 * reads their live activity, which the comparator would otherwise repeat for
 * every pair it compares.
 */
export function sortSidebarEntries(entries: readonly SidebarEntry[], mode: ProjectSortMode): SidebarEntry[] {
  switch (mode) {
    case 'manual':
      return [...entries].sort((a, b) => (a.position - b.position) || (a.createdAt - b.createdAt));
    case 'createdAt':
      return [...entries].sort((a, b) => b.createdAt - a.createdAt);
    case 'lastActivity': {
      const rank = new Map(entries.map((entry) => [entry, rankOf(entry)]));
      return [...entries].sort((a, b) => (rank.get(b)! - rank.get(a)!) || a.name.localeCompare(b.name));
    }
  }
}

/** One list's sorted tree, with live status and activity from the stores. */
export function sidebarListTree(threads: readonly Thread[], groups: readonly ThreadGroup[]): SidebarTreeNode[] {
  return buildSidebarThreadTree({
    threads: threads.filter((thread) => !thread.forkPreparing),
    groups,
    statusOf: (thread) => getEffectiveThreadStatus(thread),
    waitingOnOf: getThreadWaitingOn,
    unreachableMachineOf: (thread) => unreachableThreadMachineName(thread.id, thread.projectId),
    activityOf: (thread) => getThreadLiveActivityAt(thread),
  });
}

/**
 * The numbered jump targets in the order a newly expanded sidebar renders
 * them: top-level front-burner pins of each open project, and a folded
 * project's focused thread when it holds a front-burner pin. Pins sit above
 * the preview cut, so no list limit applies.
 */
function listedJumpThreadIds(pane: ThreadPane | null): string[] {
  const query = sidebarSearchQuery();
  if (!isSidebarSectionShown('projects', query !== '')) return [];
  const buckets = listedSidebarBuckets(query);
  const entries = sortSidebarEntries(
    buildSidebarEntries({ visible: sidebarBackendVisible, previous: [] })
      .filter((entry) => searchListsEntry(entry, buckets, query)),
    getProjectSortMode(),
  );
  const ids = new Set<string>();
  for (const entry of entries) {
    const threads = buckets.threadsByProject.get(entry.rowKey) ?? [];
    if (entry.expanded || (query !== '' && entryHasRows(entry, buckets))) {
      for (const node of sidebarListTree(threads, buckets.groupsByProject.get(entry.rowKey) ?? [])) {
        if (node.kind === 'thread' && sidebarPinGroup(node.thread) === 'front') ids.add(node.thread.id);
      }
    } else {
      const focused = pane ? threads.find((thread) => pane.isShowingThread(thread.id)) : undefined;
      if (focused && sidebarPinGroup(focused) === 'front') ids.add(focused.id);
    }
    if (ids.size >= SIDEBAR_JUMP_LIMIT) break;
  }
  return [...ids].slice(0, SIDEBAR_JUMP_LIMIT);
}

/**
 * The numbered jump targets, first to last. The rendered rows decide while
 * the sidebar shows them, so a jump matches the hint pills. A collapsed
 * sidebar renders none (compact has no rail and always renders the list),
 * so the order comes from the stores and the sidebar stays collapsed.
 */
export function sidebarJumpThreadIds(pane: ThreadPane | null): string[] {
  if (sidebarPresentation() === 'rail') return listedJumpThreadIds(pane);
  return getSidebarJumpThreadIds();
}

export interface SidebarJumpGroup {
  id: string;
  name: string;
  projectName: string;
  memberCount: number;
  threads: Thread[];
}

export interface SidebarGroupJumpSnapshot {
  visibleGroups: SidebarJumpGroup[];
  focusedGroup: SidebarJumpGroup | null;
  focusedThreadId: string | null;
}

/**
 * Non-empty groups and their sorted members in sidebar order (capped at
 * SIDEBAR_JUMP_LIMIT), derived from the same store projection ProjectsSection
 * renders. Works identically when the sidebar or a group is collapsed so Mod+G
 * jump pills and jump targets stay 1:1. Projects folded locally mid-search in
 * ProjectsSection remain listed here (matching listedJumpThreadIds); when any
 * target row is not mounted in the sidebar DOM, GroupJumpOverlay presents the
 * numbered list so pills and jumps still agree.
 */
export function readSidebarGroupJumpSnapshot(pane: ThreadPane | null): SidebarGroupJumpSnapshot {
  const focusedThreadId = pane?.threadId ?? null;
  const focusedThread = focusedThreadId
    ? (getThreadById(focusedThreadId) ?? pane?.thread ?? null)
    : (pane?.thread ?? null);
  const focusedGroupId = focusedThread?.groupId || null;

  const query = sidebarSearchQuery();
  const projectsShown = isSidebarSectionShown('projects', query !== '');
  const buckets = listedSidebarBuckets(query);
  const entries = sortSidebarEntries(
    buildSidebarEntries({ visible: sidebarBackendVisible, previous: [] })
      .filter((entry) => searchListsEntry(entry, buckets, query)),
    getProjectSortMode(),
  );

  const visibleGroups: SidebarJumpGroup[] = [];
  let focusedGroup: SidebarJumpGroup | null = null;

  for (const entry of entries) {
    const entryGroups = buckets.groupsByProject.get(entry.rowKey) ?? [];
    if (entryGroups.length === 0) continue;
    const expanded = projectsShown && (entry.expanded || (query !== '' && entryHasRows(entry, buckets)));
    const hasFocusedGroup = focusedGroupId !== null && entryGroups.some((group) => group.id === focusedGroupId);
    if (!expanded && !hasFocusedGroup) continue;

    const threads = buckets.threadsByProject.get(entry.rowKey) ?? [];
    for (const node of sidebarListTree(threads, entryGroups)) {
      if (node.kind !== 'group' || node.children.length === 0) continue;
      const item: SidebarJumpGroup = {
        id: node.group.id,
        name: node.group.name,
        projectName: entry.name,
        memberCount: node.children.length,
        threads: node.children.slice(0, SIDEBAR_JUMP_LIMIT).map((child) => child.thread),
      };
      if (expanded && visibleGroups.length < SIDEBAR_JUMP_LIMIT) {
        visibleGroups.push(item);
      }
      if (focusedGroupId !== null && node.group.id === focusedGroupId) {
        focusedGroup = item;
      }
    }
  }

  return { visibleGroups, focusedGroup, focusedThreadId };
}

/**
 * Reachable threads ordered for `thread.nextAttention` (`alt+a`), ignoring
 * the sidebar search query and respecting the device filter:
 *   - Tier A: threads waiting on you (`threadWaitsOnYou`) or with blocked workers (`needYou > 0`).
 *   - Tier B: threads with unread completions (`hasUnread`), excluding failed/interrupted.
 * Within each tier: Assistants first (when enabled), then visible projects in
 * the active sort order, each in `sidebarListTree` order.
 */
export function sidebarAttentionQueue(): Thread[] {
  const buckets = listedSidebarBuckets('');
  const ordered: Thread[] = [];
  const seen = new Set<string>();
  const collect = (nodes: readonly SidebarTreeNode[]) => {
    for (const node of nodes) {
      if (node.kind === 'thread') {
        if (!seen.has(node.thread.id)) {
          seen.add(node.thread.id);
          ordered.push(node.thread);
        }
      } else {
        for (const child of node.children) {
          if (!seen.has(child.thread.id)) {
            seen.add(child.thread.id);
            ordered.push(child.thread);
          }
        }
      }
    }
  };
  if (anyAssistantsOn()) {
    collect(sidebarListTree(buckets.assistants, []));
  }
  const entries = sortSidebarEntries(
    buildSidebarEntries({ visible: sidebarBackendVisible, previous: [] }),
    getProjectSortMode(),
  );
  for (const entry of entries) {
    collect(sidebarListTree(
      buckets.threadsByProject.get(entry.rowKey) ?? [],
      buckets.groupsByProject.get(entry.rowKey) ?? [],
    ));
  }

  const reachable: Thread[] = [];
  const ownedByParent = new Set<string>();
  for (const thread of ordered) {
    if (!backendReachable(threadMachine(thread.id, thread.projectId))) continue;
    reachable.push(thread);
    for (const workerId of getThreadWorkerCounts(thread.id).needYouIds) {
      ownedByParent.add(workerId);
    }
  }

  const tierA: Thread[] = [];
  const tierB: Thread[] = [];
  const claimedWorkerWaits = new Set<string>();
  for (const thread of reachable) {
    const liveStatus = getEffectiveThreadStatus(thread);
    const counts = getThreadWorkerCounts(thread.id);
    const ownWait = threadWaitsOnYou(thread, liveStatus) && !ownedByParent.has(thread.id);
    let workerWait = false;
    if (counts.needYouIds.length > 0) {
      for (const workerId of counts.needYouIds) {
        if (!claimedWorkerWaits.has(workerId)) {
          workerWait = true;
          claimedWorkerWaits.add(workerId);
        }
      }
    } else if (counts.needYou > 0) {
      workerWait = true;
    }

    if (ownWait || workerWait) {
      tierA.push(thread);
    } else if (
      !threadWaitsOnYou(thread, liveStatus)
      && liveStatus !== 'error'
      && liveStatus !== 'setup-failed'
      && liveStatus !== 'interrupted'
      && hasUnread(thread)
    ) {
      tierB.push(thread);
    }
  }
  return [...tierA, ...tierB];
}
