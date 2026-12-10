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
import { isWorkflowResolved, patchWorkflowItems, patchWorkflowSoftStop, workflowAttentionCount } from './workflowData';
import { readComputerRows, retainUnavailableComputerRows } from './computerRows';
import { attachedBackends, backendById, onBackendDetached, onBackendsChanged, requireEntityBackend, withBackendTarget } from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { noteProject, noteThread, noteWorkflowItem, projectBackend, workflowItemBackend, workflowItemIdsForProject } from '../transport/entityIndex';
import { addProjectDeletedObserver } from './projects.svelte';
import { getAttachedBackends } from './attachedBackends.svelte';
import { registerIdleCacheTrimmer } from './idleCacheTrim';
import { createRefreshScheduler, type RefreshScheduler } from '../utils/refreshScheduler';
import { createStore } from '../utils/store.svelte';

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

const store = createStore();
const runs = store.raw<WorkItem[]>(() => []);
const costsByProject = store.collection(new Map<string, Record<string, number>>());
const costs = store.raw<Record<string, number>>(() => ({}));
const catalogs = store.raw<ReadonlyMap<string, WorkflowDefinitionCatalog>>(() => new Map());
const details = store.raw<ReadonlyMap<string, WorkflowItemDetail>>(() => new Map());
const livePhases = store.raw<ReadonlyMap<string, WorkflowLivePhase>>(() => new Map());
const receipts = store.raw<ReadonlyMap<string, WorkflowResolvedReceipt>>(() => new Map());
const paused = store.raw<ReadonlyMap<BackendKey, boolean>>(() => new Map());
const overlayLoaded = store.state(() => false);
const loading = store.state(() => false);
const loadError = store.state<string | null>(() => null);

const lastProjectIds = store.value<string[]>(() => []);
const inFlight = store.value<Promise<void> | null>(() => null);
const detailLoads = store.collection(new Map<string, { promise: Promise<WorkflowItemDetail | null> | null }>());
const detailRefreshSchedulers = store.collection(new Map<string, RefreshScheduler>());
const detailLastRefreshAt = store.collection(new Map<string, number>());
const overlayMountedCount = store.value(() => 0);
const attentionRequested = store.value(() => false);
// Revisions are fresh objects compared by identity, so a read that began
// before a reset never matches one that began after it.
const listRevision = store.value<object>(() => ({}));
const projectRevision = store.value<object>(() => ({}));
const engineRevisions = store.collection(new Map<BackendKey, object>());
// One token per runs read in flight.
const runsReadsInFlight = store.collection(new Set<object>());

function flattenCosts(): Record<string, number> {
  const flat: Record<string, number> = {};
  for (const projectCosts of costsByProject.values()) {
    Object.assign(flat, projectCosts);
  }
  return flat;
}

export function getWorkflowRuns(): readonly WorkItem[] {
  return runs.current;
}

export function getWorkflowRun(itemId: string): WorkItem | undefined {
  return runs.current.find((item) => item.id === itemId);
}

export function getWorkflowAttentionCount(): number {
  return workflowAttentionCount(runs.current);
}

export function getWorkflowCosts(): Readonly<Record<string, number>> {
  return costs.current;
}

export function getWorkflowCatalog(projectId: string): WorkflowDefinitionCatalog | undefined {
  return catalogs.current.get(projectId);
}

export function getWorkflowDetail(itemId: string): WorkflowItemDetail | undefined {
  return details.current.get(itemId);
}

export function getWorkflowLivePhase(itemId: string): WorkflowLivePhase | undefined {
  return livePhases.current.get(itemId);
}

export function getWorkflowReceipts(): ReadonlyMap<string, WorkflowResolvedReceipt> {
  return receipts.current;
}

export function getWorkflowReceipt(itemId: string): WorkflowResolvedReceipt | undefined {
  return receipts.current.get(itemId);
}

export function isWorkflowEnginePaused(backend?: BackendKey): boolean {
  if (backend !== undefined) return paused.current.get(backend) === true;
  const computers = getAttachedBackends();
  return computers.length > 0 && computers.every((entry) => paused.current.get(entry.id) === true);
}

export function isWorkflowOverlayLoaded(): boolean {
  return overlayLoaded.current;
}

export function isWorkflowLoading(): boolean {
  return loading.current;
}

export function getWorkflowLoadError(): string | null {
  return loadError.current;
}

/**
 * Session receipts (§4.3 "resolved (this session)"). They keep an acted-on run
 * in the sweep set long enough to show its green receipt before the cursor
 * advances, and are dropped when the overlay closes.
 */
export function recordWorkflowReceipt(receipt: WorkflowResolvedReceipt): void {
  receipts.current = new Map(receipts.current).set(receipt.itemId, receipt);
}

/** Drops session receipts whose run has since re-parked for attention
 * (`needs-human` or `failed`) at a newer stop (for example, attempt 2 of a
 * same-phase human reject loop). A run reaching `done` after an approval keeps
 * its session receipt so the sweep advances to the all-clear summary. */
function pruneStaleReceipts(items: readonly WorkItem[]): void {
  if (receipts.current.size === 0) return;
  let next: Map<string, WorkflowResolvedReceipt> | null = null;
  for (const item of items) {
    const receipt = receipts.current.get(item.id);
    if (!receipt?.resolvedStop) continue;
    if (item.state !== 'needs-human' && item.state !== 'failed') continue;
    const stop = receipt.resolvedStop;
    const sameStop =
      item.state === stop.state
      && (item.reason ?? '') === stop.reason
      && (item.currentPhaseId ?? '') === stop.phaseId
      && (item.endedAt ?? 0) === stop.endedAt;
    if (sameStop) continue;
    next ??= new Map(receipts.current);
    next.delete(item.id);
  }
  if (next) receipts.current = next;
}

export function clearWorkflowReceipts(): void {
  if (receipts.current.size === 0) return;
  receipts.current = new Map();
}

export function isWorkflowOverlayMounted(): boolean {
  return overlayMountedCount.current > 0;
}

/** Tracks whether any WorkflowsPane surface is mounted so background refreshes
 * when the pane is closed only query unresolved attention rows. */
export function retainWorkflowOverlay(): () => void {
  overlayMountedCount.current += 1;
  let released = false;
  return () => {
    if (released) return;
    released = true;
    overlayMountedCount.current = Math.max(0, overlayMountedCount.current - 1);
  };
}

/**
 * Boot hydration for the footer badge. Never toasts: a backend that has no
 * workflow engine yet is the ordinary case, and the sidebar must not shout
 * about it on every launch.
 */
export async function hydrateWorkflowAttention(): Promise<void> {
  attentionRequested.current = true;
  try {
    await readRuns(listsEveryRun());
  } catch (err) {
    console.warn('workflows: attention hydration failed:', err);
  }
}

/**
 * Whether a runs read lists every run or only the unresolved ones. The overlay
 * lists every run from the start of its load until it unmounts. Every read
 * supersedes the reads before it, so a narrower read in that window would
 * replace the overlay's listing with attention rows alone and leave Recent
 * empty until unrelated activity.
 */
function listsEveryRun(): boolean {
  return inFlight.current !== null || overlayMountedCount.current > 0;
}

async function readRuns(all: boolean): Promise<void> {
  const revision = {};
  listRevision.current = revision;
  const read = {};
  runsReadsInFlight.add(read);
  try {
    await readComputerRows<WorkItem>(
      () => all ? WorkflowListItems('') : WorkflowListUnresolvedItems(''),
      (item, backend) => {
        if (revision !== listRevision.current) return;
        noteWorkflowItem(item.id, backend, item.projectId);
        if (item.projectId) noteProject(item.projectId, backend);
        if (item.triageThreadId) noteThread(item.triageThreadId, backend);
      }, (result) => {
        if (revision === listRevision.current) {
          const nextRuns = retainUnavailableComputerRows(runs.current, result, (item) => workflowItemBackend(item.id));
          runs.current = nextRuns;
          pruneStaleReceipts(nextRuns);
        } else if (overlayLoaded.current || attentionRequested.current || listsEveryRun()) {
          // A post-deadline share superseded by a project deletion still proves
          // that computer is now reachable: reconcile once so surviving runs on
          // other projects are not left absent until unrelated activity.
          refreshWorkflowRunsSoon();
        }
      });
  } finally {
    runsReadsInFlight.delete(read);
  }
}

/**
 * Full overlay hydration. `projectIds` are the projects the sidebar knows
 * about; projects carrying runs are added so a run in a project the caller
 * did not list still gets its catalog.
 */
export async function loadWorkflowsOverlayData(projectIds: readonly string[]): Promise<void> {
  lastProjectIds.current = [...projectIds];
  if (inFlight.current) return inFlight.current;
  loading.current = true;
  // A load a reset superseded writes nothing after it.
  let run: Promise<void> | null = null;
  const superseded = () => inFlight.current !== run;
  run = (async () => {
    try {
      await Promise.all([
        readRuns(true),
        ...attachedBackends().map((entry) => resyncWorkflowEngineState(entry.id)),
      ]);
      // The project ids below are the newer load's, and so is the revision
      // its project reads are fenced on.
      if (superseded()) return;
      const ids = new Set(lastProjectIds.current.filter(Boolean));
      for (const item of runs.current) if (item.projectId) ids.add(item.projectId);
      await loadProjectScopedData([...ids]);
      if (superseded()) return;
      overlayLoaded.current = true;
      loadError.current = null;
    } catch (err) {
      if (superseded()) return;
      loadError.current = userFacingError(err, 'Could not load workflows.');
      addErrorToast(loadError.current, err);
    } finally {
      if (!superseded()) {
        loading.current = false;
        inFlight.current = null;
      }
    }
  })();
  inFlight.current = run;
  return run;
}

async function loadProjectScopedData(projectIds: readonly string[]): Promise<void> {
  const revision = {};
  projectRevision.current = revision;
  const loaded = await Promise.all(projectIds.map(async (projectId) => {
    let backend: BackendKey;
    try { backend = requireEntityBackend(projectBackend(projectId)); }
    catch { return null; } // A removed project's old view may still be closing.
    const computer = backendById(backend);
    const [catalog, itemCosts] = await Promise.all([
      withBackendTarget(backend, () => WorkflowListDefinitions(projectId)).catch(() => null),
      withBackendTarget(backend, () => WorkflowListItemCosts(projectId)).catch(() => null),
    ]);
    return { projectId, backend, computer, catalog, costs: itemCosts };
  }));
  if (revision !== projectRevision.current) return;
  const nextCatalogs = new Map<string, WorkflowDefinitionCatalog>();
  const nextCostsByProject = new Map<string, Record<string, number>>();
  for (const entry of loaded) {
    if (!entry) continue;
    if (backendById(entry.backend) !== entry.computer || projectBackend(entry.projectId) !== entry.backend) continue;
    const catalog = entry.catalog ?? catalogs.current.get(entry.projectId);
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
  catalogs.current = nextCatalogs;
  costs.current = flattenCosts();
}

const runsRefreshScheduler = createRefreshScheduler({
  name: 'workflowRuns',
  delayMs: REFRESH_DEBOUNCE_MS,
  maxWaitMs: REFRESH_MAX_WAIT_MS,
  run: async () => {
    const all = listsEveryRun();
    if (!all && !overlayLoaded.current && !attentionRequested.current) return;
    try {
      await readRuns(all);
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
        if (!details.current.has(itemId) && !detailLoads.has(itemId)) return;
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
  if (!details.current.has(itemId) && !detailLoads.has(itemId)) return;
  const lastAt = detailLastRefreshAt.get(itemId) ?? 0;
  const idle = !detailLoads.has(itemId) && Date.now() - lastAt >= DETAIL_REFRESH_DEBOUNCE_MS;
  const scheduler = getOrCreateDetailScheduler(itemId);
  scheduler.request(idle ? { immediate: true } : undefined);
}

function refreshWorkflowDetailNow(itemId: string): void {
  detailRefreshSchedulers.get(itemId)?.reset();
  if (details.current.has(itemId) || detailLoads.has(itemId)) {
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
    const cached = details.current.get(itemId);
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
      details.current = new Map(details.current).set(itemId, detail);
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
  if (details.current.size === 0) return;
  const kept = rootItemId !== null ? details.current.get(rootItemId) : undefined;
  if (rootItemId === null || kept === undefined) {
    details.current = new Map();
    return;
  }
  if (details.current.size === 1) return;
  details.current = new Map([[rootItemId, kept]]);
}

export function applyWorkflowItemState(event: WorkflowItemStateEvent): void {
  if (!event || typeof event.itemId !== 'string' || event.itemId === '') return;
  listRevision.current = {};
  const known = runs.current.some((item) => item.id === event.itemId);
  runs.current = known ? patchWorkflowItems(runs.current, event) : runs.current;
  // An event supersedes outstanding list reads, but carries only part of the
  // row (no endedAt, for example). Reconcile once after the event burst.
  refreshWorkflowRunsSoon();
  refreshWorkflowDetailNow(event.itemId);
  if (event.to !== 'running') {
    const next = new Map(livePhases.current);
    if (next.delete(event.itemId)) livePhases.current = next;
    // A run returning to needs-human or failed after a prior session action
    // needs fresh controls and sweep inclusion rather than inheriting the
    // earlier stop's receipt. A transition to done keeps the approval receipt
    // so the sweep can advance cleanly to all-clear.
    if (receipts.current.has(event.itemId) && (event.to === 'needs-human' || event.to === 'failed')) {
      const nextReceipts = new Map(receipts.current);
      nextReceipts.delete(event.itemId);
      receipts.current = nextReceipts;
    }
  }
}

export function applyWorkflowPhaseState(event: WorkflowPhaseStateEvent): void {
  if (!event || typeof event.itemId !== 'string' || event.itemId === '') return;
  livePhases.current = new Map(livePhases.current).set(event.itemId, {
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
  listRevision.current = {};
  runs.current = patchWorkflowSoftStop(runs.current, event.itemId, event.armed);
  refreshWorkflowRunsSoon();
  refreshWorkflowDetailNow(event.itemId);
}

export function applyWorkflowEngineState(event: WorkflowEngineStateEvent, backend: BackendKey = HOME_BACKEND): void {
  if (!event || typeof event.paused !== 'boolean') return;
  engineRevisions.set(backend, {});
  paused.current = new Map(paused.current).set(backend, event.paused);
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
  const revision = {};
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
  if (!overlayLoaded.current) return;
  void loadProjectScopedData(catalogs.current.size > 0 ? [...catalogs.current.keys()] : lastProjectIds.current);
}

onBackendsChanged(() => {
  if (attentionRequested.current || overlayLoaded.current) refreshWorkflowRunsSoon();
});

function dropWorkflowItems(removed: ReadonlySet<string>, removedProjectIds: readonly string[]): void {
  let costsChanged = false;
  if (removedProjectIds.length > 0) {
    const droppedProjects = new Set(removedProjectIds);
    lastProjectIds.current = lastProjectIds.current.filter((id) => !droppedProjects.has(id));
    const nextCatalogs = new Map(catalogs.current);
    let catalogChanged = false;
    for (const id of removedProjectIds) {
      if (nextCatalogs.delete(id)) catalogChanged = true;
      if (costsByProject.delete(id)) costsChanged = true;
    }
    if (catalogChanged) catalogs.current = nextCatalogs;
  }
  if (removed.size > 0) {
    runs.current = runs.current.filter((item) => !removed.has(item.id));
    const nextDetails = new Map(details.current);
    const nextLivePhases = new Map(livePhases.current);
    const nextReceipts = new Map(receipts.current);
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
    details.current = nextDetails;
    livePhases.current = nextLivePhases;
    receipts.current = nextReceipts;
  }
  if (costsChanged) costs.current = flattenCosts();
}

onBackendDetached(({ backendId, projectIds, workflowItemIds }) => {
  dropWorkflowItems(new Set(workflowItemIds), projectIds);
  const nextPaused = new Map(paused.current);
  nextPaused.delete(backendId);
  engineRevisions.delete(backendId);
  paused.current = nextPaused;
});

store.onReset(() => {
  runsRefreshScheduler.reset();
  disposeAllDetailSchedulers();
});

const wiring = store.wiring((life) => {
  life.add(addProjectDeletedObserver((_key, projectId) => {
    const removed = new Set(workflowItemIdsForProject(projectId));
    for (const item of runs.current) {
      if (item.projectId === projectId) removed.add(item.id);
    }
    for (const [id, detail] of details.current) {
      if (detail.item?.projectId === projectId) removed.add(id);
    }
    dropWorkflowItems(removed, [projectId]);
    // Always bump listRevision so late post-deadline shares from readComputerRows
    // cannot revive rows for the deleted project after the last read settles.
    listRevision.current = {};
    if (runsReadsInFlight.size > 0) {
      refreshWorkflowRunsSoon();
    }
  }));
  // Release cached workflow catalogs, details, costs and resolved runs (with
  // their live phases and receipts) once the overlay is closed and idle;
  // unresolved runs remain in `runs` for the footer badge and the composer
  // tray, which is what a closed overlay's refresh lists anyway, and
  // reopening the overlay rehydrates full project data on demand.
  life.add(registerIdleCacheTrimmer(() => {
    if (overlayMountedCount.current > 0 || inFlight.current !== null) return;
    const resolved = new Set<string>();
    for (const item of runs.current) if (isWorkflowResolved(item)) resolved.add(item.id);
    if (resolved.size > 0) dropWorkflowItems(resolved, []);
    projectRevision.current = {};
    disposeAllDetailSchedulers();
    detailLoads.clear();
    if (catalogs.current.size > 0) catalogs.current = new Map();
    if (details.current.size > 0) details.current = new Map();
    costsByProject.clear();
    if (Object.keys(costs.current).length > 0) costs.current = {};
    overlayLoaded.current = false;
  }));
});

/** Drops a deleted project's runs and trims resolved runs when idle: wired at boot by stores/wireAppStores.ts. */
export function wireWorkflowRuns(): () => void {
  return wiring();
}
