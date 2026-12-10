// Read the sidebar's catalogs in a test that cares about one of them.
//
// The projects, the threads under them and the groups that gather those
// threads are one read (lib/stores/sidebarCatalogs.ts), so a test that wants
// the project store populated reads all three. This installs an empty answer
// for whichever of the three the test did not mock itself, so a test states
// only the catalog it is about, and so an unmocked binding cannot fail the
// read and arm a retry timer the test never expected.
import { getBindingMock, setBindingMock } from '../mocks/bindings-app';
import { resetRegistry } from '../resetRegistry';
import { loadSidebarCatalogs } from '../../lib/stores/sidebarCatalogs';

const CATALOG_BINDINGS = ['ListProjects', 'ListThreads', 'ListThreadGroups'] as const;

/**
 * Read every attached computer's projects, threads and groups, answering
 * empty for any of the three the test has not mocked. Resolves once the
 * round's thread window has ended, as the boot's does.
 */
export async function readSidebarCatalogs(): Promise<void> {
  for (const name of CATALOG_BINDINGS) {
    if (getBindingMock(name) === undefined) setBindingMock(name, async () => []);
  }
  await loadSidebarCatalogs();
}

const SIDEBAR_STORES = {
  catalogLoad: 'src/lib/stores/catalogLoad.svelte.ts',
  sidebarCatalogs: 'src/lib/stores/sidebarCatalogs.ts',
  projects: 'src/lib/stores/projects.svelte.ts',
  continuity: 'src/lib/stores/sidebarEntryContinuity.svelte.ts',
  threads: 'src/lib/stores/threads.svelte.ts',
  threadGroups: 'src/lib/stores/threadGroups.svelte.ts',
} as const;

/**
 * Restart the named sidebar stores mid-test and leave the rest of the
 * client as it is: `catalogLoad` and `sidebarCatalogs` back to a client
 * that has heard from no computer while the project rows stay, say. A
 * restart resets each store's own state and keeps its registries and
 * wiring (`store.restart`), so no registration between modules changes.
 */
export async function restartSidebarStores(...stores: (keyof typeof SIDEBAR_STORES)[]): Promise<void> {
  const errors = await resetRegistry.resetModules(stores.map((name) => SIDEBAR_STORES[name]));
  if (errors.length === 1) throw errors[0];
  if (errors.length > 1) throw new AggregateError(errors, 'sidebar store restart failed');
}
