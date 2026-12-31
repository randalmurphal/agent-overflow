// What the sidebar lists, derived once by `Sidebar.svelte` and read by every
// presentation of it: the docked sidebar, the peek and the collapsed rail.
// The rules are in ./sidebarEntries.ts and ./sidebarListing.ts; this module
// only keeps their results stable across derivations.
import type { Thread, ThreadGroup } from '../../types/models';
import type { ThreadPane } from '../../stores/thread.svelte';
import { unreachableThreadMachineName } from '../../stores/attachedBackends.svelte';
import { getProjectSortMode } from '../../stores/sidebar.svelte';
import { sidebarBackendVisible } from '../../stores/sidebarDevices.svelte';
import { getEffectiveThreadStatus, getThreadWaitingOn } from '../../stores/threadStatuses.svelte';
import { getThreadWorkerCounts } from '../../stores/threadWorkerSummaries.svelte';
import { disambiguatedPathLabels, type PathLabel } from '../../utils/pathDisplay';
import {
  rollupProjectThreads,
  rollupRailSignals,
  sameThreadStatusPill,
  type SidebarRailSignals,
  type SidebarStatusRollup,
} from '../../utils/sidebarTreeView';
import { reuseUnchangedBuckets } from '../../utils/stableBuckets';
import { buildSidebarEntries, type SidebarEntry } from './sidebarEntries';
import { listedSidebarBuckets, searchListsEntry, sortSidebarEntries } from './sidebarListing';

export interface SidebarModel {
  /** The search query the lists are filtered by; '' for none. */
  readonly query: string;
  /** Every entry the device filter shows, unsearched and unsorted. */
  readonly entries: readonly SidebarEntry[];
  /** The entries the search lists, in the current sort order. */
  readonly visibleEntries: readonly SidebarEntry[];
  /** Each visible entry's label by entry id, told apart from the rows beside it. */
  readonly labels: ReadonlyMap<string, PathLabel>;
  /** Listed threads and groups by entry rowKey, filtered by the query. */
  readonly threadsByProject: Map<string, Thread[]>;
  readonly groupsByProject: Map<string, ThreadGroup[]>;
  /** The Assistants section's rows, filtered by the query. */
  readonly assistants: readonly Thread[];
}

/** `query` is the filter the presentation shows; '' where it shows none. */
export function createSidebarModel(query: () => string): SidebarModel {
  const currentQuery = $derived(query());

  // One derivation of every entry and of everything a header shows or the
  // list sorts by. An entry keeps its identity while nothing about it changed.
  let previousEntries: readonly SidebarEntry[] = [];
  const entries = $derived.by(() => {
    const built = buildSidebarEntries({ visible: sidebarBackendVisible, previous: previousEntries });
    previousEntries = built;
    return built;
  });

  // Threads and groups bucketed by sidebar ENTRY (a repo checked out on two
  // attached machines is one entry, and both machines' rows sit under it),
  // with the assistants' rows apart.
  //
  // The maps are re-minted per derivation, and the ROWS inside them are
  // stable references. A bucket whose rows did not change keeps its array,
  // so a thread change rebuilds only its own project's tree; the identity
  // cutoffs downstream (visibleEntries here, sameSidebarVisibleRows in
  // SidebarTreeList) keep a streaming beat off the DOM.
  let previousThreads: ReadonlyMap<string, Thread[]> = new Map();
  let previousGroups: ReadonlyMap<string, ThreadGroup[]> = new Map();
  let previousAssistants: ReadonlyMap<'assistants', Thread[]> = new Map();
  const buckets = $derived.by(() => {
    const next = listedSidebarBuckets(currentQuery);
    previousThreads = reuseUnchangedBuckets(previousThreads, next.threadsByProject);
    previousGroups = reuseUnchangedBuckets(previousGroups, next.groupsByProject);
    previousAssistants = reuseUnchangedBuckets(previousAssistants, new Map([['assistants', next.assistants] as const]));
    return { ...next, assistants: previousAssistants.get('assistants') ?? next.assistants };
  });

  // Apart from the buckets, so a project thread's change does not wake what
  // reads the assistants.
  const assistants = $derived(buckets.assistants);

  // Identity cutoff: streaming beats bump the per-project activity box
  // (getProjectLiveActivityAt), which wakes this derived on every flush
  // while a turn runs. When the re-sort lands in the same order the PREVIOUS
  // array is returned, so the animated project each-block (FLIP measure =
  // forced layout) never reconciles for a beat that changed no ordering.
  let previousVisible: readonly SidebarEntry[] = [];
  const visibleEntries = $derived.by(() => {
    const next = sortSidebarEntries(
      currentQuery === '' ? entries : entries.filter((entry) => searchListsEntry(entry, buckets, currentQuery)),
      getProjectSortMode(),
    );
    if (next.length === previousVisible.length && next.every((entry, i) => entry === previousVisible[i])) {
      return previousVisible;
    }
    previousVisible = next;
    return next;
  });

  // Duplicate names are legal (paths are the unique key), so a label is a
  // name alone while it is the only one listed, and takes a dim parent-dir
  // prefix while its twin is listed too.
  const labels = $derived(disambiguatedPathLabels(visibleEntries));

  return {
    get query() { return currentQuery; },
    get entries() { return entries; },
    get visibleEntries() { return visibleEntries; },
    get labels() { return labels; },
    get threadsByProject() { return buckets.threadsByProject; },
    get groupsByProject() { return buckets.groupsByProject; },
    get assistants() { return assistants; },
  };
}

/**
 * The one status dot for a list of threads whose rows are not shown: a
 * folded project or Assistants section, or a rail tile. `threads` answers
 * null while the rows show. A rollup that says the same keeps its identity.
 */
export function createStatusRollup(threads: () => readonly Thread[] | null): { readonly current: SidebarStatusRollup | null } {
  let previous: SidebarStatusRollup | null = null;
  const current = $derived.by(() => {
    const listed = threads();
    const next = listed === null ? null : rollupProjectThreads({
      threads: listed,
      statusOf: (thread) => getEffectiveThreadStatus(thread),
      waitingOnOf: getThreadWaitingOn,
      unreachableMachineOf: (thread) => unreachableThreadMachineName(thread.id, thread.projectId),
    });
    if (
      previous !== null && next !== null
      && previous.liveStatus === next.liveStatus
      && sameThreadStatusPill(previous.pill, next.pill)
    ) {
      return previous;
    }
    previous = next;
    return next;
  });
  return { get current() { return current; } };
}

/**
 * Disjoint rail-tile signals: waiting count (including blocked workers) plus
 * the top status dot over everything else. Keeps its identity while unchanged.
 */
export function createRailSignals(threads: () => readonly Thread[]): { readonly current: SidebarRailSignals } {
  let previous: SidebarRailSignals | null = null;
  const current = $derived.by(() => {
    const next = rollupRailSignals({
      threads: threads(),
      statusOf: (thread) => getEffectiveThreadStatus(thread),
      waitingOnOf: getThreadWaitingOn,
      unreachableMachineOf: (thread) => unreachableThreadMachineName(thread.id, thread.projectId),
      workerNeedYouOf: (threadId) => getThreadWorkerCounts(threadId).needYou,
      workerNeedYouIdsOf: (threadId) => getThreadWorkerCounts(threadId).needYouIds,
    });
    if (
      previous !== null
      && previous.needYou === next.needYou
      && previous.activity?.liveStatus === next.activity?.liveStatus
      && sameThreadStatusPill(previous.activity?.pill ?? null, next.activity?.pill ?? null)
    ) {
      return previous;
    }
    previous = next;
    return next;
  });
  return { get current() { return current; } };
}

/**
 * The listed thread the focused pane shows, if any. Reads the pane's
 * per-thread signal when it has one, so a thread switch in another project
 * does not wake the caller.
 */
export function threadShownIn(pane: ThreadPane | null, threads: readonly Thread[]): Thread | null {
  if (!pane) return null;
  if (typeof pane.isShowingThread === 'function') {
    return threads.find((thread) => pane.isShowingThread(thread.id)) ?? null;
  }
  const activeId = pane.threadId;
  return activeId ? threads.find((thread) => thread.id === activeId) ?? null : null;
}
