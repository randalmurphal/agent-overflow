// The in-app updater's actions only Settings → Updates runs: the version
// picker and Close terminals. They live apart from updates.svelte.ts, which
// the startup bundle loads for the update badge, so they load with the
// Settings page that calls them. The state they read and write is the
// store's (getUpdateState).

import { CloseTerminalsForUpdate, ListReleases, type ReleaseSummary } from './bindings';
import { getUpdateState, isUpdateFlowBusy } from './updates.svelte';
import { hasScope } from '../transport/scopes';
import { withBackendTarget } from '../transport/backends';
import { HOME_BACKEND } from '../transport/backendKey';
import { userFacingError } from '../utils/userFacingError';

/**
 * loadVersions fetches the installable releases for the Other versions picker.
 * Lazy: call it the first time the user expands the disclosure. Read-only — it
 * never downloads or installs. On success it defaults the selection to the
 * latest stable so the picker opens on the safe choice.
 */
export async function loadVersions(): Promise<void> {
  const state = getUpdateState();
  if (!state.supported || state.versionsLoading) return;
  state.versionsLoading = true;
  state.versionsError = '';
  try {
    const releases = await ListReleases();
    state.availableVersions = releases;
    state.versionsLoaded = true;
    // Default (or re-anchor) the selection to the latest stable. Re-anchor only
    // when the current pick is gone, so a reload doesn't clobber a deliberate
    // selection that's still valid.
    if (!releases.some((r) => r.tag === state.selectedTag)) {
      state.selectedTag = releases.find((r) => r.isLatest)?.tag ?? releases[0]?.tag ?? '';
    }
  } catch (err) {
    state.versionsError = userFacingError(err, 'Could not load available versions.');
  } finally {
    state.versionsLoading = false;
  }
}

/** selectVersion sets which release the Other versions picker will install. */
export function selectVersion(tag: string): void {
  getUpdateState().selectedTag = tag;
}

/** selectedVersion returns the currently-selected release summary, if any. */
export function selectedVersion(): ReleaseSummary | undefined {
  const state = getUpdateState();
  return state.availableVersions.find((r) => r.tag === state.selectedTag);
}

/**
 * canInstallSelected reports whether the Other versions Install is valid for
 * the current selection: a real, non-current release while nothing else is in
 * flight. Reinstalling the running version is a no-op, so it's disallowed.
 */
export function canInstallSelected(): boolean {
  const v = selectedVersion();
  if (!v || v.isCurrent) return false;
  return !isUpdateFlowBusy(getUpdateState().phase);
}

/**
 * canCloseTerminalsForUpdate reports whether the waiting restart waits for
 * open terminals alone, which this page may close.
 */
export function canCloseTerminalsForUpdate(): boolean {
  const state = getUpdateState();
  return (
    state.phase === 'waiting' &&
    state.waitingKind === 'terminals' &&
    hasScope('access:admin', HOME_BACKEND) &&
    hasScope('terminal:operate', HOME_BACKEND)
  );
}

/**
 * closeTerminalsForUpdate closes this computer's open terminals so the
 * waiting restart proceeds; updater:restart reports it. The backend
 * refuses unless the restart still waits for them alone.
 */
export async function closeTerminalsForUpdate(): Promise<void> {
  const state = getUpdateState();
  if (!canCloseTerminalsForUpdate() || state.closingTerminals) return;
  state.closingTerminals = true;
  state.closeTerminalsError = '';
  try {
    await withBackendTarget(HOME_BACKEND, () => CloseTerminalsForUpdate());
  } catch (err) {
    // A refusal that answers after the wait ended belongs to no wait shown.
    if (state.phase === 'waiting') {
      state.closeTerminalsError = userFacingError(err, 'Could not close the terminals.');
    }
  } finally {
    state.closingTerminals = false;
  }
}
