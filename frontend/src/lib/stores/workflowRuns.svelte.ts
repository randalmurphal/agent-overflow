// The live workflow cache the overlay reads (UI-SPEC §2.1: "Data rides the
// typed `workflow:*` event channel; RPCs through `stores/bindings.ts`").
//
// Two hydration scopes, deliberately different in weight:
//   - attention — one `WorkflowListUnresolvedItems('')` at boot so the footer
//     badge is authoritative on app open (§7: the badge re-surfaces, a missed
//     notification never loses work). Summaries only: no snapshot, no seeds,
//     no digest.
//   - overlay — the full listing plus per-project catalogs and costs, loaded
//     when the overlay opens.
//
// Run DETAIL (phases, units, artifacts, outputs, spend) is loaded for the ONE
// run the overlay is looking at and evicted the moment it looks at another, so
// frontend memory stays bounded by what is on screen (root CLAUDE.md principle
// 4). It is deliberately root-only: a run's SHAPE — the whole called tree, its
// waves, its frontier — belongs to `stores/workflowRunMap.svelte.ts`, which
// fetches the tree in one call and patches it from events. Nothing here walks
// children, and nothing here should start again (RUN-MAP §4.2).

import type {
  WorkItem,
  WorkflowDefinitionCatalog,
  WorkflowEngineStateEvent,
  WorkflowItemDetail,
  WorkflowItemStateEvent,
  WorkflowPhaseStateEvent,
  WorkflowResolvedReceipt,
  WorkflowSoftStopEvent,
} from '../types/workflow';
import {
  WorkflowGetEngineState,
  WorkflowGetItem,
  WorkflowListDefinitions,
  WorkflowListItemCosts,
  WorkflowListItems,
  WorkflowListUnresolvedItems,
} from './bindings';
import { addErrorToast } from './toast.svelte';
import { userFacingError } from '../utils/userFacingError';
import { patchWorkflowItems, patchWorkflowSoftStop, workflowAttentionCount } from './workflowData';
import { readComputerRows, retainUnavailableComputerRows } from './computerRows';
import { attachedBackends, backendById, onBackendDetached, onBackendsChanged, requireEntityBackend, withBackendTarget } from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { noteProject, noteThread, noteWorkflowItem, projectBackend, workflowItemBackend, workflowItemIdsForProject } from '../transport/entityIndex';
import { addProjectDeletedObserver } from './projects.svelte';
import { getAttachedBackends } from './attachedBackends.svelte';
import { registerIdleCacheTrimmer } from '../utils/idleCacheTrim';
import { createRefreshScheduler, type RefreshScheduler } from '../utils/refreshScheduler';

const REFRESH_DEBOUNCE_MS = 200;
const REFRESH_MAX_WAIT_MS = REFRESH_DEBOUNCE_MS;
const DETAIL_REFRESH_DEBOUNCE_MS = 150;
const DETAIL_REFRESH_MAX_WAIT_MS = 1_000;

export interface WorkflowLivePhase {
  phaseId: string;
  attempt: number;
  status: string;
  unitId: string;
}

let runs = $state.raw<WorkItem[]>([]);
const costsByProject = new Map<string, Record<string, number>>();
let costs = $state.raw<Record<string, number>>({});
let catalogs = $state.raw<ReadonlyMap<string, WorkflowDefinitionCatalog>>(new Map());
let details = $state.raw<ReadonlyMap<string, WorkflowItemDetail>>(new Map());
let livePhases = $state.raw<ReadonlyMap<string, WorkflowLivePhase>>(new Map());
let receipts = $state.raw<ReadonlyMap<string, WorkflowResolvedReceipt>>(new Map());
let paused = $state.raw<ReadonlyMap<BackendKey, boolean>>(new Map());
let overlayLoaded = $state(false);
let loading = $state(false);
let loadError = $state<string | null>(null);

let lastProjectIds: string[] = [];
let inFlight: Promise<void> | null = null;
const detailLoads = new Map<string, { promise: Promise<WorkflowItemDetail | null> | null }>();
const detailRefreshSchedulers = new Map<string, RefreshScheduler>();
const detailLastRefreshAt = new Map<string, number>();
let overlayMountedCount = 0;
let listRevision = 0;
let runsReadsInFlight = 0;
let projectRevision = 0;
let attentionRequested = false;
const engineRevisions = new Map<BackendKey, number>();

function flattenCosts(): Record<string, number> {
  const flat: Record<string, number> = {};
  for (const projectCosts of costsByProject.values()) {
    Object.assign(flat, projectCosts);
  }
  return flat;
}

export function getWorkflowRuns(): readonly WorkItem[] {
  return runs;
}

export function getWorkflowRun(itemId: string): WorkItem | undefined {
  return runs.find((item) => item.id === itemId);
}

export function getWorkflowAttentionCount(): number {
  return workflowAttentionCount(runs);
}

export function getWorkflowCosts(): Readonly<Record<string, number>> {
  return costs;
}

export function getWorkflowCatalog(projectId: string): WorkflowDefinitionCatalog | undefined {
  return catalogs.get(projectId);
}

export function getWorkflowDetail(itemId: string): WorkflowItemDetail | undefined {
  return details.get(itemId);
}

export function getWorkflowLivePhase(itemId: string): WorkflowLivePhase | undefined {
  return livePhases.get(itemId);
}

export function getWorkflowReceipts(): ReadonlyMap<string, WorkflowResolvedReceipt> {
  return receipts;
}

export function getWorkflowReceipt(itemId: string): WorkflowResolvedReceipt | undefined {
  return receipts.get(itemId);
}

export function isWorkflowEnginePaused(backend?: BackendKey): boolean {
  if (backend !== undefined) return paused.get(backend) === true;
  const computers = getAttachedBackends();
  return computers.length > 0 && computers.every((entry) => paused.get(entry.id) === true);
}

export function isWorkflowOverlayLoaded(): boolean {
  return overlayLoaded;
}

export function isWorkflowLoading(): boolean {
  return loading;
}

export function getWorkflowLoadError(): string | null {
  return loadError;
}

/**
 * Session receipts (§4.3 "resolved (this session)"). They keep an acted-on run
 * in the sweep set long enough to show its green receipt before the cursor
 * advances, and are dropped when the overlay closes.
 */
export function recordWorkflowReceipt(receipt: WorkflowResolvedReceipt): void {
  receipts = new Map(receipts).set(receipt.itemId, receipt);
}

export function clearWorkflowReceipts(): void {
  if (receipts.size === 0) return;
  receipts = new Map();
}

export function isWorkflowOverlayMounted(): boolean {
  return overlayMountedCount > 0;
}

/** Tracks whether any WorkflowsPane surface is mounted so background refreshes
 * when the pane is closed only query unresolved attention rows. */
export function retainWorkflowOverlay(): () => void {
  overlayMountedCount += 1;
  let released = false;
  return () => {
    if (released) return;
    released = true;
    overlayMountedCount = Math.max(0, overlayMountedCount - 1);
  };
}

/**
 * Boot hydration for the footer badge. Never toasts: a backend that has no
 * workflow engine yet is the ordinary case, and the sidebar must not shout
 * about it on every launch.
 */
export async function hydrateWorkflowAttention(): Promise<void> {
  attentionRequested = true;
  try {
    await readRuns(false);
  } catch (err) {
    console.warn('workflows: attention hydration failed:', err);
  }
}

async function readRuns(all: boolean): Promise<void> {
  const revision = ++listRevision;
  runsReadsInFlight += 1;
  try {
    await readComputerRows<WorkItem>(
      () => all ? WorkflowListItems('') : WorkflowListUnresolvedItems(''),
      (item, backend) => {
        if (revision !== listRevision) return;
        noteWorkflowItem(item.id, backend, item.projectId);
        if (item.projectId) noteProject(item.projectId, backend);
        if (item.triageThreadId) noteThread(item.triageThreadId, backend);
      }, (result) => {
        if (revision === listRevision) {
          runs = retainUnavailableComputerRows(runs, result, (item) => workflowItemBackend(item.id));
        } else if (overlayLoaded || attentionRequested) {
          // A post-deadline share superseded by a project deletion still proves
          // that computer is now reachable: reconcile once so surviving runs on
          // other projects are not left absent until unrelated activity.
          refreshWorkflowRunsSoon();
        }
      });
  } finally {
    runsReadsInFlight -= 1;
  }
}

/**
 * Full overlay hydration. `projectIds` are the projects the sidebar knows
 * about; projects carrying runs are added so a run in a project the caller
 * did not list still gets its catalog.
 */
export async function loadWorkflowsOverlayData(projectIds: readonly string[]): Promise<void> {
  lastProjectIds = [...projectIds];
  if (inFlight) return inFlight;
  loading = true;
  inFlight = (async () => {
    try {
      await Promise.all([
        readRuns(true),
        ...attachedBackends().map((entry) => resyncWorkflowEngineState(entry.id)),
      ]);
      const ids = new Set(lastProjectIds.filter(Boolean));
      for (const item of runs) if (item.projectId) ids.add(item.projectId);
      await loadProjectScopedData([...ids]);
      overlayLoaded = true;
      loadError = null;
    } catch (err) {
      loadError = userFacingError(err, 'Could not load workflows.');
      addErrorToast(loadError, err);
    } finally {
      loading = false;
      inFlight = null;
    }
  })();
  return inFlight;
}

async function loadProjectScopedData(projectIds: readonly string[]): Promise<void> {
  const revision = ++projectRevision;
  const loaded = await Promise.all(projectIds.map(async (projectId) => {
    let backend: BackendKey;
    try { backend = requireEntityBackend(projectBackend(projectId)); }
    catch { return null; } // A removed project's old view may still be closing.
    const computer = backendById(backend);
    const [catalog, costs] = await Promise.all([
      withBackendTarget(backend, () => WorkflowListDefinitions(projectId)).catch(() => null),
      withBackendTarget(backend, () => WorkflowListItemCosts(projectId)).catch(() => null),
    ]);
    return { projectId, backend, computer, catalog, costs };
  }));
  if (revision !== projectRevision) return;
  const nextCatalogs = new Map<string, WorkflowDefinitionCatalog>();
  const nextCostsByProject = new Map<string, Record<string, number>>();
  for (const entry of loaded) {
    if (!entry) continue;
    if (backendById(entry.backend) !== entry.computer || projectBackend(entry.projectId) !== entry.backend) continue;
    const catalog = entry.catalog ?? catalogs.get(entry.projectId);
    if (catalog) nextCatalogs.set(entry.projectId, catalog);
    if (entry.costs) {
      const projectCosts: Record<string, number> = {};
      for (const [itemId, cost] of Object.entries(entry.costs)) {
        if (typeof cost === 'number' && Number.isFinite(cost)) projectCosts[itemId] = cost;
      }
      if (Object.keys(projectCosts).length > 0) nextCostsByProject.set(entry.projectId, projectCosts);
    } else {
      const prior = costsByProject.get(entry.projectId);
      if (prior) nextCostsByProject.set(entry.projectId, prior);
    }
  }
  costsByProject.clear();
  for (const [projectId, projectCosts] of nextCostsByProject) costsByProject.set(projectId, projectCosts);
  catalogs = nextCatalogs;
  costs = flattenCosts();
}

const runsRefreshScheduler = createRefreshScheduler({
  name: 'workflowRuns',
  delayMs: REFRESH_DEBOUNCE_MS,
  maxWaitMs: REFRESH_MAX_WAIT_MS,
  run: async () => {
    if (!overlayLoaded && !attentionRequested) return;
    const readAll = overlayLoaded && overlayMountedCount > 0;
    try {
      await readRuns(readAll);
    } catch (err) {
      console.warn('workflows: run refresh failed:', err);
    }
  },
});

function disposeDetailScheduler(itemId: string): void {
  const scheduler = detailRefreshSchedulers.get(itemId);
  if (scheduler !== undefined) {
    scheduler.dispose();
    detailRefreshSchedulers.delete(itemId);
  }
  detailLastRefreshAt.delete(itemId);
}

function disposeAllDetailSchedulers(): void {
  for (const scheduler of detailRefreshSchedulers.values()) scheduler.dispose();
  detailRefreshSchedulers.clear();
  detailLastRefreshAt.clear();
}

function getOrCreateDetailScheduler(itemId: string): RefreshScheduler {
  let scheduler = detailRefreshSchedulers.get(itemId);
  if (scheduler === undefined) {
    scheduler = createRefreshScheduler({
      name: `workflowDetail:${itemId}`,
      delayMs: DETAIL_REFRESH_DEBOUNCE_MS,
      maxWaitMs: DETAIL_REFRESH_MAX_WAIT_MS,
      run: async () => {
        if (!details.has(itemId) && !detailLoads.has(itemId)) return;
        detailLastRefreshAt.set(itemId, Date.now());
        await loadWorkflowDetail(itemId, true);
      },
    });
    detailRefreshSchedulers.set(itemId, scheduler);
  }
  return scheduler;
}

/** Re-list runs without re-fetching catalogs. Coalesced and serialized across bursts. */
export function refreshWorkflowRunsSoon(): void {
  runsRefreshScheduler.request();
}

/** Leading-edge + rate-bounded trailing refresh for high-frequency phase-state
 * reloads (e.g. fan-out waves): runs immediately after a quiet period,
 * coalescing bursts within `DETAIL_REFRESH_MAX_WAIT_MS` without starving open
 * run detail. */
function scheduleWorkflowDetailRefresh(itemId: string): void {
  if (!details.has(itemId) && !detailLoads.has(itemId)) return;
  const lastAt = detailLastRefreshAt.get(itemId) ?? 0;
  const idle = !detailLoads.has(itemId) && Date.now() - lastAt >= DETAIL_REFRESH_DEBOUNCE_MS;
  const scheduler = getOrCreateDetailScheduler(itemId);
  scheduler.request(idle ? { immediate: true } : undefined);
}

function refreshWorkflowDetailNow(itemId: string): void {
  detailRefreshSchedulers.get(itemId)?.reset();
  if (details.has(itemId) || detailLoads.has(itemId)) {
    detailLastRefreshAt.set(itemId, Date.now());
    void loadWorkflowDetail(itemId, true);
  }
}

/**
 * Load one run's detail. Single-flight per run, so the mount effect and an
 * event-driven force reload landing together read once; `force` bypasses the
 * cache but still joins nothing, because a forced reload exists precisely to
 * replace what the cache holds.
 */
export async function loadWorkflowDetail(itemId: string, force = false): Promise<WorkflowItemDetail | null> {
  if (!itemId) return null;
  if (!force) {
    const cached = details.get(itemId);
    if (cached) return cached;
    const pending = detailLoads.get(itemId);
    if (pending?.promise) return pending.promise;
  }
  const pending = { promise: null as Promise<WorkflowItemDetail | null> | null };
  detailLoads.set(itemId, pending);
  const load = (async () => {
    try {
      const backend = requireEntityBackend(workflowItemBackend(itemId));
      const computer = backendById(backend);
      const detail = await withBackendTarget(backend, () => WorkflowGetItem(itemId));
      const detailProjectId = detail.item?.projectId;
      if (
        detailLoads.get(itemId) !== pending ||
        backendById(backend) !== computer ||
        (detailProjectId !== undefined && detailProjectId !== '' && projectBackend(detailProjectId) !== backend)
      ) {
        return null;
      }
      details = new Map(details).set(itemId, detail);
      return detail;
    } catch (err) {
      if (detailLoads.get(itemId) === pending) addErrorToast(userFacingError(err, 'Could not load this run.'), err);
      return null;
    } finally {
      if (detailLoads.get(itemId) === pending) detailLoads.delete(itemId);
    }
  })();
  pending.promise = load;
  return load;
}

/**
 * Drop every cached detail but the run the overlay is looking at. No child
 * walk: only the focused root is ever loaded, so "keep" is one id.
 *
 * This runs inside an `$effect` that READS `details`, so a write when nothing
 * is dropped re-enters the effect forever. The guard is therefore "is the cache
 * already exactly the root", not a size comparison — `rootItemId` names the run
 * whether or not its detail has landed yet, and a size check would keep
 * rewriting an already-minimal cache.
 */
export function retainWorkflowDetails(rootItemId: string | null): void {
  for (const id of detailLoads.keys()) if (id !== rootItemId) detailLoads.delete(id);
  for (const id of Array.from(detailRefreshSchedulers.keys())) {
    if (id !== rootItemId) disposeDetailScheduler(id);
  }
  if (details.size === 0) return;
  const kept = rootItemId !== null ? details.get(rootItemId) : undefined;
  if (rootItemId === null || kept === undefined) {
    details = new Map();
    return;
  }
  if (details.size === 1) return;
  details = new Map([[rootItemId, kept]]);
}

export function applyWorkflowItemState(event: WorkflowItemStateEvent): void {
  if (!event || typeof event.itemId !== 'string' || event.itemId === '') return;
  listRevision++;
  const known = runs.some((item) => item.id === event.itemId);
  runs = known ? patchWorkflowItems(runs, event) : runs;
  // An event supersedes outstanding list reads, but carries only part of the
  // row (no endedAt, for example). Reconcile once after the event burst.
  refreshWorkflowRunsSoon();
  refreshWorkflowDetailNow(event.itemId);
  if (event.to !== 'running') {
    const next = new Map(livePhases);
    if (next.delete(event.itemId)) livePhases = next;
  }
}

export function applyWorkflowPhaseState(event: WorkflowPhaseStateEvent): void {
  if (!event || typeof event.itemId !== 'string' || event.itemId === '') return;
  livePhases = new Map(livePhases).set(event.itemId, {
    phaseId: event.phaseId ?? '',
    attempt: event.attempt ?? 0,
    status: event.status ?? '',
    unitId: event.unitId ?? '',
  });
  scheduleWorkflowDetailRefresh(event.itemId);
}

export function applyWorkflowSoftStop(event: WorkflowSoftStopEvent): void {
  if (!event || typeof event.itemId !== 'string' || event.itemId === '') return;
  if (typeof event.armed !== 'boolean') return;
  listRevision++;
  runs = patchWorkflowSoftStop(runs, event.itemId, event.armed);
  refreshWorkflowRunsSoon();
  refreshWorkflowDetailNow(event.itemId);
}

export function applyWorkflowEngineState(event: WorkflowEngineStateEvent, backend: BackendKey = HOME_BACKEND): void {
  if (!event || typeof event.paused !== 'boolean') return;
  engineRevisions.set(backend, (engineRevisions.get(backend) ?? 0) + 1);
  paused = new Map(paused).set(backend, event.paused);
}

/**
 * Transport-gap recovery for `workflow:engine-state`. The channel is
 * edge-triggered — one frame when the engine pauses or resumes, and nothing
 * afterwards restates it — so a dropped frame leaves the pause banner and every
 * pause-gated affordance describing the opposite of what the engine is doing,
 * indefinitely. `WorkflowGetEngineState` is the authority.
 */
export async function resyncWorkflowEngineState(backend: BackendKey = HOME_BACKEND): Promise<void> {
  const computer = backendById(backend);
  const revision = (engineRevisions.get(backend) ?? 0) + 1;
  engineRevisions.set(backend, revision);
  try {
    const state = await withBackendTarget(backend, () => WorkflowGetEngineState());
    if (state && engineRevisions.get(backend) === revision && backendById(backend) === computer) applyWorkflowEngineState(state, backend);
  } catch (err) {
    console.warn('workflows: engine state resync failed:', err);
  }
}

/** A definition file was written through the app (studio save path). */
export function applyWorkflowDefinitionsChanged(): void {
  if (!overlayLoaded) return;
  void loadProjectScopedData([...catalogs.keys()].length > 0 ? [...catalogs.keys()] : lastProjectIds);
}

onBackendsChanged(() => {
  if (attentionRequested || overlayLoaded) refreshWorkflowRunsSoon();
});

function dropWorkflowItems(removed: ReadonlySet<string>, removedProjectIds: readonly string[]): void {
  let costsChanged = false;
  if (removedProjectIds.length > 0) {
    const droppedProjects = new Set(removedProjectIds);
    lastProjectIds = lastProjectIds.filter((id) => !droppedProjects.has(id));
    const nextCatalogs = new Map(catalogs);
    let catalogChanged = false;
    for (const id of removedProjectIds) {
      if (nextCatalogs.delete(id)) catalogChanged = true;
      if (costsByProject.delete(id)) costsChanged = true;
    }
    if (catalogChanged) catalogs = nextCatalogs;
  }
  if (removed.size > 0) {
    runs = runs.filter((item) => !removed.has(item.id));
    const nextDetails = new Map(details);
    const nextLivePhases = new Map(livePhases);
    const nextReceipts = new Map(receipts);
    for (const id of removed) {
      nextDetails.delete(id);
      detailLoads.delete(id);
      disposeDetailScheduler(id);
      nextLivePhases.delete(id);
      nextReceipts.delete(id);
    }
    for (const [projectId, projectCosts] of costsByProject) {
      let projectMutated = false;
      for (const id of removed) {
        if (id in projectCosts) {
          delete projectCosts[id];
          projectMutated = true;
          costsChanged = true;
        }
      }
      if (projectMutated && Object.keys(projectCosts).length === 0) costsByProject.delete(projectId);
    }
    details = nextDetails;
    livePhases = nextLivePhases;
    receipts = nextReceipts;
  }
  if (costsChanged) costs = flattenCosts();
}

addProjectDeletedObserver((_key, projectId) => {
  const removed = new Set(workflowItemIdsForProject(projectId));
  for (const item of runs) {
    if (item.projectId === projectId) removed.add(item.id);
  }
  for (const [id, detail] of details) {
    if (detail.item?.projectId === projectId) removed.add(id);
  }
  dropWorkflowItems(removed, [projectId]);
  // Always bump listRevision so late post-deadline shares from readComputerRows
  // cannot revive rows for the deleted project after runsReadsInFlight reaches 0.
  listRevision += 1;
  if (runsReadsInFlight > 0) {
    refreshWorkflowRunsSoon();
  }
});

onBackendDetached(({ backendId, projectIds, workflowItemIds }) => {
  dropWorkflowItems(new Set(workflowItemIds), projectIds);
  const nextPaused = new Map(paused);
  nextPaused.delete(backendId);
  engineRevisions.delete(backendId);
  paused = nextPaused;
});

export function resetWorkflowRunsForTest(): void {
  runsRefreshScheduler.reset();
  disposeAllDetailSchedulers();
  overlayMountedCount = 0;
  inFlight = null;
  detailLoads.clear();
  listRevision++;
  runsReadsInFlight = 0;
  projectRevision++;
  attentionRequested = false;
  engineRevisions.clear();
  lastProjectIds = [];
  runs = [];
  costsByProject.clear();
  costs = {};
  catalogs = new Map();
  details = new Map();
  livePhases = new Map();
  receipts = new Map();
  paused = new Map();
  overlayLoaded = false;
  loading = false;
  loadError = null;
}

// Release cached workflow catalogs, details, and costs once the overlay is
// closed and idle; unresolved runs remain in `runs` for the footer badge, and
// reopening the overlay rehydrates full project data on demand.
registerIdleCacheTrimmer(() => {
  if (overlayMountedCount > 0 || inFlight !== null) return;
  projectRevision++;
  disposeAllDetailSchedulers();
  detailLoads.clear();
  if (catalogs.size > 0) catalogs = new Map();
  if (details.size > 0) details = new Map();
  costsByProject.clear();
  if (Object.keys(costs).length > 0) costs = {};
  overlayLoaded = false;
});
