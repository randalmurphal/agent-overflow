import type { Item } from '../types/models';
import type { ItemDeltaEvent, ItemMetaEvent, ItemPatchEvent } from '../types/events';
import type { UserMessageRevertedEvent } from '../types/messageRevert';
import type { BackendKey } from '../transport/backendKey';
import { registerWatchedScopeSource, registerWatchedThreadSource, refreshWatchedThreads } from './watchedThreads';
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import { errString } from '../utils/errors';
import { holdBackendRecovery } from './transportRecovery';
import { createStore } from '../utils/store.svelte';

export type TimelineMutation =
  | { kind: 'upsert'; items: Item[] }
  | { kind: 'delta'; event: ItemDeltaEvent }
  | { kind: 'meta'; event: ItemMetaEvent }
  | { kind: 'patch'; event: ItemPatchEvent }
  | { kind: 'remove'; itemId: string }
  | { kind: 'revert'; event: UserMessageRevertedEvent };

export interface TimelineSurface {
  threadId: string;
  /**
   * The subagent scope roots whose rows this surface reads, within
   * `threadId`. The backend sends a child row only to a connection naming
   * its scope, so a scoped surface names every scope it admits rows from
   * while it is registered, and calls `refreshWatchedThreads` when that set
   * changes. Absent for a surface that reads root rows only.
   */
  scopeRootIds?(): Iterable<string>;
  backend(): BackendKey | undefined;
  apply(mutation: TimelineMutation): void;
  refresh(): Promise<void>;
  /** Reveal all received text now and settle what that completes. */
  snapToReceived(): void;
}

const store = createStore();
const surfaces = store.collection(new Set<TimelineSurface>());

export function registerTimelineSurface(surface: TimelineSurface): () => void {
  surfaces.add(surface);
  refreshWatchedThreads();
  return () => { surfaces.delete(surface); refreshWatchedThreads(); };
}

export function applyTimelineMutation(threadId: string, mutation: TimelineMutation): void {
  for (const surface of surfaces) {
    if (surface.threadId !== threadId) continue;
    try {
      surface.apply(mutation);
    } catch (error) {
      reportFrontendDiagnostic('Timeline surface mutation failed', errString(error));
    }
  }
}

/** Snap every registered surface (or those matching `shouldSnap`); one failure does not skip the others. */
export function snapTimelineSurfacesToReceived(shouldSnap?: (backend: BackendKey | undefined) => boolean): void {
  for (const surface of surfaces) {
    if (shouldSnap && !shouldSnap(surface.backend())) continue;
    try {
      surface.snapToReceived();
    } catch (error) {
      reportFrontendDiagnostic('Timeline surface reveal snap failed', errString(error));
    }
  }
}

/**
 * Refresh every surface, or only the surfaces showing `threads`, or owned
 * by `backend`, when given. With `includeUnowned`, a backend-scoped refresh
 * also covers surfaces whose owner is not known yet (`undefined`) while
 * still skipping surfaces known to belong to another computer.
 */
export function refreshTimelineSurfaces(
  which: { threads?: ReadonlySet<string>; backend?: BackendKey; includeUnowned?: boolean } = {},
): void {
  for (const surface of surfaces) {
    if (which.threads && !which.threads.has(surface.threadId)) continue;
    const owner = surface.backend();
    if (which.backend !== undefined && owner !== which.backend) {
      if (!(which.includeUnowned && owner === undefined)) continue;
    }
    const work = surface.refresh();
    if (owner !== undefined) holdBackendRecovery(owner, work);
    void work.catch(error => reportFrontendDiagnostic('Timeline recovery failed', errString(error)));
  }
}

const wiring = store.wiring((life) => {
  life.add(registerWatchedThreadSource(() => Array.from(surfaces, surface => surface.threadId)));
  life.add(registerWatchedScopeSource(function* () {
    for (const surface of surfaces) {
      if (!surface.scopeRootIds) continue;
      for (const scopeRootId of surface.scopeRootIds()) yield { threadId: surface.threadId, scopeRootId };
    }
  }));
});

/** Contributes every timeline surface's thread and scopes to the watched set: wired at boot by stores/wireAppStores.ts. */
export function wireTimelineSurfaces(): () => void {
  return wiring();
}
