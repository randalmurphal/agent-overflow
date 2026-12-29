// The composition root of the startup stores: every registration one of
// them makes into another (a listener, an observer, a source, a bridge),
// installed once at boot by main.ts rather than as each module loads.
//
// Each module owns its wiring as a `wire…` export over `store.wiring`
// (utils/store.svelte.ts), which a reset releases and the test reset
// registry installs again before every test (src/test/config/testResets.ts).
// A module outside the startup graph (a lazy chunk, or a component module
// the stores layer cannot import) installs its own wiring as it loads;
// `lib/architecture.test.ts` holds both rules.
import { wireAgentPane } from './agentPane.svelte';
import { wireAppForeground } from './appForeground';
import { wireBackgroundTaskOutput } from './backgroundTaskOutput.svelte';
import { wireBrowserActions } from './browserActions';
import { wireBrowserActionWire } from './browserActionWire';
import { wireBrowserCompanion } from './browserCompanion.svelte';
import { wireBrowserDownloads } from './browserDownloads.svelte';
import { wireBrowserPageChords } from './browserPageChords';
import { wireCompanionPanes } from './companionPanes.svelte';
import { wireCompanionStash } from './companionStash';
import { wireComputerCatalogWriter } from './computerCatalogWriter';
import { wireDiffReviewComments } from './diffReviewComments.svelte';
import { wireEditors } from './editors.svelte';
import { wireLiveCodeSpans } from './liveCodeSpans.svelte';
import { wireMessageRevert } from './eventsMessageRevert';
import { wirePaneDensity } from './paneDensity.svelte';
import { wirePaneFind } from './paneFind.svelte';
import { wirePaneLayout } from './paneLayout.svelte';
import { wirePanes } from './panes.svelte';
import { wireProjects } from './projects.svelte';
import { wireProposedPlans } from './proposedPlans.svelte';
import { wirePrReviewStore } from './prReviewStore.svelte';
import { wireSettingsOverlay } from './settingsOverlay.svelte';
import { wireSidebarCatalogs } from './sidebarCatalogs';
import { wireSidebarEntryContinuity } from './sidebarEntryContinuity.svelte';
import { wireSystemStats } from './systemStats.svelte';
import { wireThreadGroups } from './threadGroups.svelte';
import { wireThreadItemCache } from './threadItemCache';
import { wireThreadPaneCompanions } from './threadPaneCompanions';
import { wireThreads } from './threads.svelte';
import { wireThreadStatuses } from './threadStatuses.svelte';
import { wireThreadTitleGeneration } from './threadTitleGeneration.svelte';
import { wireThreadWakes } from './threadWakes.svelte';
import { wireThreadWorkerSummaries } from './threadWorkerSummaries.svelte';
import { wireTicketPanes } from './ticketPanes.svelte';
import { wireTimelineCatchup } from './timelineCatchup';
import { wireTimelineSurfaces } from './timelineSurfaces';
import { wireTrackerConnections } from './trackerConnections.svelte';
import { wireTrackerProjectBoards } from './trackerProjectBoards.svelte';
import { wireTransportStatus } from './transportStatus.svelte';
import { wireWorkflowRuns } from './workflowRuns.svelte';
import { wireWorkflowsOverlay } from './workflowsOverlay.svelte';
import { wireWorkingSprites } from './workingSprites.svelte';
import { createStore } from '../utils/store.svelte';

/** Every startup module's wiring. */
const APP_STORE_WIRING: readonly (() => () => void)[] = [
  wireAgentPane,
  wireAppForeground,
  wireBackgroundTaskOutput,
  wireBrowserActions,
  wireBrowserActionWire,
  wireBrowserCompanion,
  wireBrowserDownloads,
  wireBrowserPageChords,
  wireCompanionPanes,
  wireCompanionStash,
  wireComputerCatalogWriter,
  wireDiffReviewComments,
  wireEditors,
  wireLiveCodeSpans,
  wireMessageRevert,
  wirePaneDensity,
  wirePaneFind,
  wirePaneLayout,
  wirePanes,
  wireProjects,
  wireProposedPlans,
  wirePrReviewStore,
  wireSettingsOverlay,
  wireSidebarCatalogs,
  wireSidebarEntryContinuity,
  wireSystemStats,
  wireThreadGroups,
  wireThreadItemCache,
  wireThreadPaneCompanions,
  wireThreads,
  wireThreadStatuses,
  wireThreadTitleGeneration,
  wireThreadWakes,
  wireThreadWorkerSummaries,
  wireTicketPanes,
  wireTimelineCatchup,
  wireTimelineSurfaces,
  wireTrackerConnections,
  wireTrackerProjectBoards,
  wireTransportStatus,
  wireWorkflowRuns,
  wireWorkflowsOverlay,
  wireWorkingSprites,
];

const store = createStore();
const wiring = store.wiring((life) => {
  for (const wire of APP_STORE_WIRING) life.add(wire());
});

/**
 * Installs every startup module's wiring and returns the release, which
 * uninstalls all of it. Called again while installed it installs nothing
 * and returns the same release.
 */
export function wireAppStores(): () => void {
  return wiring();
}
