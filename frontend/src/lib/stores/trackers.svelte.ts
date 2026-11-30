// Shared per-computer gate for Jira, Tempo and Linear issue tracker
// integrations (`issueTrackersEnabled`). Every UI surface checks the computer
// an entity lives on, mirroring `assistants.svelte.ts`.

import { backendDisplayName, getAttachedBackends } from './attachedBackends.svelte';
import { computerHasSetting, getSavedSettings, getSettings, olderComputerNote } from './settings.svelte';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { threadBackend } from '../transport/entityIndex';

/**
 * Whether `backend` has issue tracker integrations turned on.
 * Turning on waits for the computer's saved confirmation so tracker surfaces
 * never race ahead of `UpdateSettings` and get refused; turning off applies
 * immediately to stop further tracker calls while the write is in flight.
 */
export function trackersOn(backend: BackendKey): boolean {
  return (
    computerHasSetting('issueTrackersEnabled', backend) &&
    getSavedSettings(backend).issueTrackersEnabled &&
    getSettings(backend).issueTrackersEnabled
  );
}

/** Whether any computer this window shows has issue trackers turned on. */
export function anyTrackersOn(): boolean {
  return getAttachedBackends().some((entry) => trackersOn(entry.id));
}

/** Whether the computer holding `threadId` has issue trackers turned on. */
export function threadTrackersOn(threadId: string): boolean {
  return trackersOn(threadBackend(threadId) ?? HOME_BACKEND);
}

/** Why issue trackers are unavailable on `backend` while turned off. */
export function trackersOffOn(backend: BackendKey): string {
  if (!computerHasSetting('issueTrackersEnabled', backend)) return olderComputerNote(backend, 'issue trackers');
  const entry = getAttachedBackends().find((candidate) => candidate.id === backend);
  const named = entry && getAttachedBackends().length > 1 ? backendDisplayName(entry) : '';
  return named
    ? `Issue trackers are turned off in Settings > Experimental on ${named}.`
    : 'Issue trackers are turned off in Settings > Experimental.';
}
