import { isPassiveConnectionFailure } from '../transport/passiveReadFailure';
import { holdBackendRecovery } from './transportRecovery';
import { iterPanes } from './panes.svelte';
import { threadBackend } from '../transport/entityIndex';
import { resyncDraftsForBackend } from './eventsDraftRows';
import { ensureKeybindingsLoaded, resyncKeybindings } from './keybindings.svelte';
import { refreshProviderMemory } from './providerMemory.svelte';
import { refreshBrowserCompanionStates } from './browserCompanion.svelte';
// Refresh computer-owned snapshots on reconnect and first attachment. Each
// read is pinned; one offline or ungranted computer cannot block the others.
import { refreshSidebarProjections } from './eventsThreadRows';
import { hasActiveOrLoadedCatalog } from './sidebarCatalogs';
import { refreshAgentWakes } from './threadWakes.svelte';
import { refreshThreadWorkerSummaries } from './threadWorkerSummaries.svelte';
import type { BackendKey } from '../transport/backendKey';
import { HOME_BACKEND } from '../transport/backendKey';
import { isFrontendOnly } from '../transport/runMode';
import { attachedBackends } from '../transport/backends';
import { hasScope } from '../transport/scopes';
import {
  getProtocolMismatchFor,
  getTransportHelloFor,
  getTransportStatusFor,
  onBackendHelloChange,
  onBackendProtocolMismatchChange,
  onBackendStatusChange,
} from './transportStatus.svelte';
import { loadClientPreferences } from './frontendPreferences.svelte';
import { loadSettings, getSettings, mirrorFrontendPreferences } from './settings.svelte';
import { preloadProviderModelsForSettings } from './providerModels.svelte';
import { loadProviderAccounts, hydrateProviderLogins } from './providerAccounts.svelte';
import { loadProviderStatuses } from './providerStatus.svelte';
import { loadProviderUpdates } from './providerUpdates.svelte';
import { hydrateRateLimitsSnapshots } from './eventsRateLimits';
import { reconcileThreadLiveActivity } from './threadLiveActivity';
import { reconcileSettledFlushes } from './flushSettlement';
import { isWorkflowOverlayLoaded, refreshWorkflowRunsSoon, resyncWorkflowEngineState } from './workflowRuns.svelte';

export function installComputerHydration(): () => void {
  let stopped = false;
  let scheduled = false;
  const pending = new Set<BackendKey>();
  const hydratedOnce = new Set<BackendKey>();
  const hadOutage = new Set<BackendKey>();
  const initialHomeStatus = getTransportStatusFor(HOME_BACKEND).status;
  if (initialHomeStatus === 'reconnecting' || initialHomeStatus === 'starting') {
    hadOutage.add(HOME_BACKEND);
  }
  function schedule(backend: BackendKey): void {
    if (isFrontendOnly() && backend === HOME_BACKEND) return;
    pending.add(backend);
    if (scheduled) return;
    scheduled = true;
    queueMicrotask(() => {
      scheduled = false;
      if (stopped) return;
      const targets = [...pending];
      pending.clear();
      let refreshRows = false;
      let hydratedAny = false;
      for (const backend of targets) {
        if (
          getTransportStatusFor(backend).status !== 'connected'
          || !getTransportHelloFor(backend)
          || getProtocolMismatchFor(backend) !== null
        ) continue;
        // On HOME's initial boot handshake (no prior outage), App.svelte's
        // mount already initiated loadSidebarCatalogs, loadSettings,
        // loadKeybindings and initial pane SyncThreadWindow. Avoid
        // superseding HOME's in-flight catalog read with a duplicate fetch,
        // while still loading any other attached (including offline) computer
        // that arrived via the bootstrap manifest after mount, and still
        // hydrating sidebar worker summaries and wakes.
        const isInitialHomeBoot = backend === HOME_BACKEND
          && !hydratedOnce.has(HOME_BACKEND)
          && !hadOutage.has(HOME_BACKEND);
        hydratedOnce.add(backend);
        hadOutage.delete(backend);
        hydratedAny = true;
        if (!isInitialHomeBoot || !attachedBackends().every((entry) => hasActiveOrLoadedCatalog(entry.id))) {
          refreshRows = true;
        }
        hydrate(backend, isInitialHomeBoot);
      }
      if (refreshRows) {
        refreshSidebarProjections();
        refreshWorkflowRunsSoon();
      } else if (hydratedAny) {
        void refreshAgentWakes();
        void refreshThreadWorkerSummaries();
        refreshWorkflowRunsSoon();
      }
    });
  }
  function hydrate(backend: BackendKey, isInitialHomeBoot: boolean): void {
    mirrorFrontendPreferences(backend);
    resyncDraftsForBackend(backend);
    if (!isInitialHomeBoot) {
      for (const pane of iterPanes()) {
        const threadId = pane.threadId;
        if (!threadId || threadBackend(threadId) !== backend || !hasScope('threads:read', backend)) continue;
        const generation = pane.switchGeneration;
        holdBackendRecovery(backend, pane.refreshFromBackend(true).catch((error: unknown) => {
          if (pane.threadId === threadId && pane.switchGeneration === generation && !isPassiveConnectionFailure(error)) {
            pane.setSessionError(`Could not synchronize conversation: ${String(error)}`, error);
          }
        }));
      }
    }
    if (backend === HOME_BACKEND) void loadClientPreferences();
    if (backend === HOME_BACKEND && hasScope('settings:read', backend)) {
      if (isInitialHomeBoot) void ensureKeybindingsLoaded();
      else void resyncKeybindings();
    }
    // The browser's state channel has no replay: what changed while away is
    // read again.
    if (backend === HOME_BACKEND) refreshBrowserCompanionStates();
    refreshProviderMemory(backend);
    if (isWorkflowOverlayLoaded()) void resyncWorkflowEngineState(backend);
    // Boot's initial read can fail while a computer is offline. Its first
    // successful connection must hydrate it just like a later reconnect.
    // Run binary detection alongside settings and wait for both before
    // preloading models so uninstalled providers are skipped on cold boot.
    const statusesReady = hasScope('access:admin', backend)
      ? loadProviderStatuses(backend)
      : Promise.resolve();
    void (async () => {
      if (!hasScope('settings:read', backend)) return;
      const [settingsLoaded] = await Promise.all([loadSettings(backend), statusesReady]);
      if (settingsLoaded) {
        await preloadProviderModelsForSettings(getSettings(backend), backend);
      }
    })();
    if (hasScope('access:admin', backend)) {
      void loadProviderAccounts(backend);
      void hydrateProviderLogins(backend);
      void loadProviderUpdates(backend);
    }
    if (hasScope('threads:read', backend)) {
      // Every thread of this computer, not only the ones with a pane: the
      // sidebar's running / blocked / compacting state has no other
      // source for a client that connected mid-turn.
      holdBackendRecovery(backend, reconcileThreadLiveActivity(backend).catch((error: unknown) => {
        if (!isPassiveConnectionFailure(error)) console.warn('Failed to refresh conversation activity:', error);
      }));
      void hydrateRateLimitsSnapshots(backend).catch((error) => {
        console.warn('Failed to refresh computer quotas:', error);
      });
    }
    // The flushed messages of threads with no pane: a settle that was
    // published while this client was away is not restated.
    holdBackendRecovery(backend, reconcileSettledFlushes(backend).catch((error: unknown) => {
      if (!isPassiveConnectionFailure(error)) console.warn('Failed to refresh pending messages:', error);
    }));
  }
  // Hello publication is intentionally deduplicated by content. A reconnect
  // to the same boot may repeat identical metadata, so connection edges are
  // independently authoritative. An initial hello can also arrive after open.
  const cancelStatus = onBackendStatusChange((backend, status) => {
    if (status.status === 'reconnecting'
      || status.status === 'starting'
      || (status.status === 'disconnected' && hydratedOnce.has(backend))) {
      hadOutage.add(backend);
    }
    if (status.status === 'connected') schedule(backend);
  });
  const cancelHello = onBackendHelloChange((backend, hello) => { if (hello) schedule(backend); });
  const cancelMismatch = onBackendProtocolMismatchChange((backend, mismatch) => { if (mismatch === null) schedule(backend); });
  // A frontend-only boot can open its local catalog before mounting the app.
  // Include computers that already completed their handshake in that interval.
  for (const entry of attachedBackends()) if (!entry.home) schedule(entry.id);
  return () => { stopped = true; pending.clear(); cancelStatus(); cancelHello(); cancelMismatch(); };
}
