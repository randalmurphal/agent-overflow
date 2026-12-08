// Setting up a computer from another one: copy reviewed preferences, clone
// projects by verified repository identity, and sign in or refresh tools on
// the destination. Each step is optional, independent and repeatable; there
// is no setup record. Every step takes its source and destination as
// arguments, captured when the person starts it, and routes each call with
// `withBackendTarget`, so switching a pane, project or Settings computer
// while a step runs cannot redirect a copy, a clone or a sign-in.
//
// The offer appears only after a pairing this window explicitly started
// (`offerComputerSetup`): a reconnect, a manifest replay, another window's
// pairing or an own-device introduction never calls it.

import { createStore } from '../utils/store.svelte';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { withBackendTarget } from '../transport/backends';
import { remoteAccessAvailable } from '../transport/buildVariant';
import { noteProject, projectBackend } from '../transport/entityIndex';
import {
  ApplyPortableSettings,
  BrowseDirectory,
  CloneProjects,
  ExportPortableSettings,
  type CloneResult,
  type InstalledToolsRefresh,
  RefreshInstalledTools,
  type PortableSettingsApplied,
} from './bindings';
import { backendDisplayName, backendReachable, getAttachedBackends } from './attachedBackends.svelte';
import { computerHasSetting, getSavedSettings, loadSettings, resyncSettings } from './settings.svelte';
import { applyProviderStatusesSnapshot } from './providerStatus.svelte';
import { noteBrowserFound } from '../utils/browserTools';
import { addProjectLocal, getProject, getProjects, updateProjectLocal } from './projects.svelte';
import type { Settings } from '../types/settings';
import { isPortableSetting, portableSettingLabel } from './portableSettings';
import { addToast } from './toast.svelte';
import { errString } from '../utils/errors';

const store = createStore();
const offer = store.raw<BackendKey | null>(() => null);
const target = store.raw<{ destination: BackendKey } | null>(() => null);

/** Offers setup for a computer this window just paired. */
export function offerComputerSetup(backend: BackendKey): void {
  if (!remoteAccessAvailable()) return;
  offer.current = backend;
}

/** The computer whose setup is offered, if any. */
export function computerSetupOffer(): BackendKey | null {
  return offer.current;
}

export function dismissComputerSetupOffer(): void {
  offer.current = null;
}

/** Opens setup for `destination`; also answers an offer for it. */
export function openComputerSetup(destination: BackendKey): void {
  if (offer.current === destination) offer.current = null;
  target.current = { destination };
}

/** The computer the setup dialog is open for. */
export function computerSetupTarget(): BackendKey | null {
  return target.current?.destination ?? null;
}

export function closeComputerSetup(): void {
  target.current = null;
}

/** The computers a setup for `destination` can copy from. */
export function setupSources(destination: BackendKey): { id: BackendKey; name: string; reachable: boolean }[] {
  return getAttachedBackends()
    .filter((entry) => entry.id !== destination)
    .map((entry) => ({ id: entry.id, name: backendDisplayName(entry), reachable: backendReachable(entry.id) }));
}

/** This window's own computer when it is not the destination, else the first other one. */
export function defaultSetupSource(destination: BackendKey): BackendKey | null {
  const sources = setupSources(destination);
  return (sources.find((s) => s.id === HOME_BACKEND && s.reachable)
    ?? sources.find((s) => s.reachable)
    ?? sources[0])?.id ?? null;
}

/**
 * Whether setup can be offered for `backend`. Only the destination has to be
 * reachable: with no other computer to copy from, its sign-in and tools step
 * still applies.
 */
export function canSetUpComputer(backend: BackendKey): boolean {
  return remoteAccessAvailable() && backendReachable(backend);
}

export function setupComputerName(backend: BackendKey): string {
  const entry = getAttachedBackends().find((candidate) => candidate.id === backend);
  return entry ? backendDisplayName(entry) : 'this computer';
}

// ---- Preferences ---------------------------------------------------------

/**
 * How one copyable preference compares between the two computers: it would
 * change; it is the same; the destination's release lacks it; the source
 * withheld it (its value depends on something not copied); or this window
 * does not copy it (a newer source's key).
 */
export type PreferenceRowStatus = 'change' | 'same' | 'older' | 'withheld' | 'unknown';

export interface PreferenceRow {
  key: string;
  label: string;
  status: PreferenceRowStatus;
  /** The destination's current value. */
  current?: unknown;
  /** The source's value. */
  incoming?: unknown;
}

export interface PreferencePreview {
  source: BackendKey;
  destination: BackendKey;
  rows: PreferenceRow[];
}

function sameValue(a: unknown, b: unknown): boolean {
  return JSON.stringify(a ?? null) === JSON.stringify(b ?? null);
}

/**
 * Reads the source's copyable preferences and the destination's current
 * settings and says, per preference, what a copy would change. A key the
 * destination's release lacks is a named skip, never written.
 */
export async function previewPreferenceCopy(source: BackendKey, destination: BackendKey): Promise<PreferencePreview> {
  const exported = await withBackendTarget(source, () => ExportPortableSettings());
  if (!(await loadSettings(destination))) {
    throw new Error(`Could not read the settings of ${setupComputerName(destination)}.`);
  }
  const saved = getSavedSettings(destination) as unknown as Record<string, unknown>;
  const rows: PreferenceRow[] = [];
  for (const [key, incoming] of Object.entries(exported.values ?? {})) {
    const row = { key, label: portableSettingLabel(key), incoming, current: saved[key] };
    if (!isPortableSetting(key)) rows.push({ key, label: key, status: 'unknown' });
    else if (!computerHasSetting(key as keyof Settings, destination)) rows.push({ ...row, status: 'older' });
    else rows.push({ ...row, status: sameValue(saved[key], incoming) ? 'same' : 'change' });
  }
  for (const key of exported.withheld ?? []) rows.push({ key, label: portableSettingLabel(key), status: 'withheld' });
  return { source, destination, rows };
}

/**
 * Writes the chosen changes of a preview on its destination in one
 * validated write. Only rows that would change, that this window copies and
 * that `chosen` names are sent.
 */
export async function applyPreferenceCopy(
  preview: PreferencePreview, chosen: ReadonlySet<string>,
): Promise<PortableSettingsApplied> {
  const values = Object.fromEntries(preview.rows
    .filter((row) => row.status === 'change' && chosen.has(row.key) && isPortableSetting(row.key))
    .map((row) => [row.key, row.incoming]));
  if (Object.keys(values).length === 0) return { applied: [], skipped: [] };
  const result = await withBackendTarget(preview.destination, () => ApplyPortableSettings(values));
  await resyncSettings(preview.destination);
  return result;
}

// ---- Projects ------------------------------------------------------------

/** Why a source project can or cannot be cloned to the destination. */
export type SetupProjectState = 'ready' | 'registered' | 'unverified' | 'no-identity';

export interface SetupProject {
  /** The source project's id. */
  id: string;
  repositoryID: string;
  name: string;
  state: SetupProjectState;
  /** The reason a project cannot be cloned, for unverified ones. */
  detail?: string;
}

function ownerOf(projectId: string): BackendKey {
  return projectBackend(projectId) ?? HOME_BACKEND;
}

/**
 * The source's projects as clone candidates: one per verified repository,
 * marked registered when the destination already has a project with that
 * repository identity.
 */
export function setupProjects(source: BackendKey, destination: BackendKey): SetupProject[] {
  const rows = getProjects().map((row) => row.project);
  const onDestination = new Set(rows
    .filter((p) => ownerOf(p.id) === destination && p.repositoryID)
    .map((p) => p.repositoryID));
  const seen = new Set<string>();
  const out: SetupProject[] = [];
  for (const project of rows) {
    if (ownerOf(project.id) !== source) continue;
    const id = project.repositoryID ?? '';
    if (!id) {
      out.push({
        id: project.id, repositoryID: '', name: project.name,
        state: project.identityError ? 'unverified' : 'no-identity',
        detail: project.identityError || undefined,
      });
      continue;
    }
    if (seen.has(id)) continue;
    seen.add(id);
    out.push({ id: project.id, repositoryID: id, name: project.name, state: onDestination.has(id) ? 'registered' : 'ready' });
  }
  return out.sort((a, b) => a.name.localeCompare(b.name));
}

/** One repository's outcome, as the destination reported it. */
export type SetupCloneResult = CloneResult;

/** A clone run on one destination: its repositories, one call each, in order. */
export interface SetupCloneRun {
  destination: BackendKey;
  parent: string;
  total: number;
  results: readonly SetupCloneResult[];
  /** The repository being cloned now, by name. */
  current: string;
  running: boolean;
  stopping: boolean;
}

const cloneRuns = store.raw<ReadonlyMap<BackendKey, SetupCloneRun>>(() => new Map());
// Destinations whose setup dialog shows the run; a run that ends unseen
// says how it went in a toast.
const shownRuns = store.collection(new Set<BackendKey>());

function putRun(run: SetupCloneRun): void {
  const next = new Map(cloneRuns.current);
  next.set(run.destination, run);
  cloneRuns.current = next;
}

/** The clone run on `destination`, running or the last one finished. */
export function setupCloneRun(destination: BackendKey): SetupCloneRun | undefined {
  return cloneRuns.current.get(destination);
}

/** Whether the setup dialog shows `destination`'s run. */
export function showSetupCloneRun(destination: BackendKey, shown: boolean): void {
  if (shown) shownRuns.add(destination);
  else shownRuns.delete(destination);
}

/** Stops `destination`'s run after the repository it is cloning now. */
export function stopSetupClone(destination: BackendKey): void {
  const run = cloneRuns.current.get(destination);
  if (run?.running) putRun({ ...run, stopping: true });
}

/** How a run's results add up, in one sentence. */
export function setupCloneSummary(results: readonly SetupCloneResult[]): string {
  const count = (status: string) => results.filter((row) => row.status === status).length;
  const parts = [
    [count('cloned'), 'cloned'],
    [count('registered'), 'existing checkout added', 'existing checkouts added'],
    [count('already_registered'), 'already there'],
    [count('skipped'), 'skipped'],
    [count('failed'), 'failed'],
  ] as const;
  const said = parts.filter(([n]) => n > 0).map(([n, one, many]) => `${n} ${n === 1 ? one : many ?? one}`);
  return said.length ? `${said.join(', ')}.` : 'Nothing to clone.';
}

/**
 * Clones `repositories` on `destination` into `parent` there, one call per
 * repository so each result shows as it lands and a stop takes effect
 * between them. Only verified repository IDs and names are sent; the
 * destination resolves each through its own forge sign-in, creates `parent`
 * when `createParent` is set and only its last folder is missing, and
 * registers a matching checkout already at the target. A call the
 * destination refuses as a whole (its folder, its version) ends the run.
 */
export function startSetupClone(
  destination: BackendKey, parent: string, createParent: boolean, repositories: readonly SetupProject[],
): void {
  if (cloneRuns.current.get(destination)?.running) return;
  const queue = repositories.filter((repo) => repo.state === 'ready' && repo.repositoryID);
  if (queue.length === 0) return;
  putRun({ destination, parent, total: queue.length, results: [], current: '', running: true, stopping: false });
  void (async () => {
    for (const [index, repo] of queue.entries()) {
      const run = cloneRuns.current.get(destination);
      if (!run) return;
      if (run.stopping) {
        const stopped = queue.slice(index).map((rest): SetupCloneResult => ({
          repositoryID: rest.repositoryID, name: rest.name, status: 'skipped', reason: 'stopped',
        }));
        putRun({ ...run, results: [...run.results, ...stopped] });
        break;
      }
      putRun({ ...run, current: repo.name });
      const request = { parent, createParent, repositories: [{ repositoryID: repo.repositoryID, name: repo.name }] };
      try {
        const answered = await withBackendTarget(destination, () => CloneProjects(request));
        for (const result of answered) applyClonedProject(destination, result);
        const now = cloneRuns.current.get(destination);
        if (!now) return;
        putRun({ ...now, results: [...now.results, ...answered] });
      } catch (err) {
        const now = cloneRuns.current.get(destination);
        if (!now) return;
        const failed: SetupCloneResult = {
          repositoryID: repo.repositoryID, name: repo.name, status: 'failed', reason: 'request_refused', message: errString(err),
        };
        const rest = queue.slice(index + 1).map((other): SetupCloneResult => ({
          repositoryID: other.repositoryID, name: other.name, status: 'skipped', reason: 'stopped',
        }));
        putRun({ ...now, results: [...now.results, failed, ...rest] });
        break;
      }
    }
    const done = cloneRuns.current.get(destination);
    if (!done) return;
    putRun({ ...done, current: '', running: false, stopping: false });
    if (!shownRuns.has(destination)) {
      const failed = done.results.some((row) => row.status === 'failed');
      addToast(failed ? 'warning' : 'success', `Cloning on ${setupComputerName(destination)}: ${setupCloneSummary(done.results)}`);
    }
  })();
}

function applyClonedProject(destination: BackendKey, result: SetupCloneResult): void {
  if (!result.project) return;
  noteProject(result.project.id, destination);
  if (getProject(result.project.id)) updateProjectLocal(result.project);
  else addProjectLocal(result.project);
}

/**
 * The folder a clone on `destination` goes to unless the person picks
 * another: `repos` in its home folder, and whether it exists yet.
 */
export async function defaultCloneFolder(destination: BackendKey): Promise<{ path: string; exists: boolean }> {
  const home = await withBackendTarget(destination, () => BrowseDirectory('~'));
  const path = `${home.path.replace(/[\\/]+$/, '')}${home.separator || '/'}repos`;
  const listing = await withBackendTarget(destination, () => BrowseDirectory(path));
  return { path, exists: listing.exists };
}

// ---- Tools ---------------------------------------------------------------

/**
 * Re-reads the login shell's PATH on `destination`, then its installed
 * provider tools and, on a headless computer, its browser. Running sessions
 * keep their environment; new ones get the refreshed PATH.
 */
export async function refreshSetupTools(destination: BackendKey): Promise<InstalledToolsRefresh> {
  const result = await withBackendTarget(destination, () => RefreshInstalledTools());
  applyProviderStatusesSnapshot(result.providers, destination);
  // Any window's refresh tells this one, whichever window's refresh found it.
  if (result.browserAvailable) noteBrowserFound(destination);
  return result;
}
