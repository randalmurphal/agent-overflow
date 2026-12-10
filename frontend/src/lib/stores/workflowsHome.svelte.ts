// What Workflows home lists (UI-SPEC §3.2): the project groups after the
// project filter and the list find's query, and the rows they hold. One
// source for the rows, the Recent counts and the empty state. The query is
// the home list find's (components/workflows/workflowsPaneFind.svelte.ts),
// never persisted: it is '' whenever that find is closed or its pane gone.

import { addProjectDeletedObserver, getProjectLabelText, getProjects } from './projects.svelte';
import { getWorkflowCatalog, getWorkflowRuns, isWorkflowOverlayMounted } from './workflowRuns.svelte';
import { workflowHomeGroups, workflowHomeRowCount, type WorkflowHomeGroup } from './workflowData';
import { getWorkflowProjectFilter } from './workflowsOverlay.svelte';
import { findNeedle } from '../utils/findMatch';
import { registerIdleCacheTrimmer } from './idleCacheTrim';
import { SvelteSet } from 'svelte/reactivity';
import { createStore } from '../utils/store.svelte';

class WorkflowsHomeList {
  query = $state('');
  readonly needle = $derived(findNeedle(this.query));
  readonly projectNames = $derived(
    new Map(getProjects().map((entry) => [entry.project.id, getProjectLabelText(entry.project.id)] as const)),
  );
  readonly groups: readonly WorkflowHomeGroup[] = $derived.by(() =>
    workflowHomeGroups(
      {
        runs: getWorkflowRuns(),
        projectNames: this.projectNames,
        projectFilter: getWorkflowProjectFilter(),
        definitionsOf: (projectId) => getWorkflowCatalog(projectId)?.workflows ?? [],
      },
      this.needle,
    ));
  readonly rowCount = $derived(workflowHomeRowCount(this.groups));
}

const store = createStore();
const home = store.raw(() => new WorkflowsHomeList());

// The projects whose Recent history the reader expanded. Held here, not in
// the group component, so a group the filter removes and restores keeps it.
const recentOpen = store.collection(new SvelteSet<string>());

/** Reactive: whether the reader expanded the project's Recent history. */
export function isWorkflowRecentOpen(projectId: string): boolean {
  return recentOpen.has(projectId);
}

export function toggleWorkflowRecent(projectId: string): void {
  if (!recentOpen.delete(projectId)) recentOpen.add(projectId);
}

/** Reactive: home's groups, filtered by the project filter and the query. */
export function getWorkflowsHomeGroups(): readonly WorkflowHomeGroup[] {
  return home.current.groups;
}

/** Reactive: the run and definition rows home lists. */
export function getWorkflowsHomeRowCount(): number {
  return home.current.rowCount;
}

/** Reactive: the query narrowing home; '' when it lists every row. */
export function getWorkflowsHomeQuery(): string {
  return home.current.query;
}

export function setWorkflowsHomeQuery(query: string): void {
  if (home.current.query !== query) home.current.query = query;
}

const wiring = store.wiring((life) => {
  // Release Svelte's cached `$derived` groups (including displayed workflow
  // definitions) when idle trim clears catalogs while the overlay is closed.
  life.add(registerIdleCacheTrimmer(() => {
    if (isWorkflowOverlayMounted()) return;
    home.current = new WorkflowsHomeList();
  }));
  life.add(addProjectDeletedObserver((_key, projectId) => {
    recentOpen.delete(projectId);
  }));
});

/** Trims the home list when idle and forgets a deleted project's expansion. The Workflows pane's chunk is lazy, so this wires itself as it loads. */
export function wireWorkflowsHome(): () => void {
  return wiring();
}

wireWorkflowsHome();
