import { describe, expect, it } from 'vitest';
import { stageBackend } from '../../test/helpers/backends';
import { buildPane, makeThread } from '../../test/helpers/chat';
import { restartSidebarStores } from '../../test/helpers/sidebarCatalogs';
import { resetRegistry } from '../../test/resetRegistry';
import { detachBackend } from '../transport/backends';
import { noteThread } from '../transport/entityIndex';
import { applyUserMessageReverted, consumeResendRevertMarker } from './eventsMessageRevert';
import { agentScopeForPane, agentStateForPane } from './agentPane.svelte';
import { setMainPaneLayoutForTest } from './paneLayout.svelte';
import { createPane, destroyPane, isThreadOpen } from './panes.svelte';
import { dropThreadsForDetachedBackend, removeDeletedThread, removeThread } from './threads.svelte';
import { addProjectLocal, deleteProjectLocal } from './projects.svelte';
import { isSettingsOpen, openSettingsOverlay } from './settingsOverlay.svelte';
import { openTool } from './toolPanes.svelte';
import { wireAppStores } from './wireAppStores';
import { getWorkflowProjectFilter, setWorkflowProjectFilter, wireWorkflowsOverlay } from './workflowsOverlay.svelte';
import type { Project } from '../types/models';

// Two bridges the root installs, each between two startup stores: a tool
// pane opened under Settings closes Settings (settingsOverlay → toolPanes),
// and a deleted project leaves the Workflows filter (workflowsOverlay →
// projects).
function project(id: string): Project {
  return { id, name: id, path: `/${id}`, sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
}

function openingAToolClosesSettings(): boolean {
  openSettingsOverlay();
  openTool('workflows');
  return !isSettingsOpen();
}

function deletingAProjectClearsTheFilter(id: string): boolean {
  addProjectLocal(project(id));
  setWorkflowProjectFilter(id);
  deleteProjectLocal(id);
  return getWorkflowProjectFilter() === '';
}

describe('wireAppStores', () => {
  it('is installed before a test as the app is at boot', () => {
    expect(openingAToolClosesSettings()).toBe(true);
    expect(deletingAProjectClearsTheFilter('booted')).toBe(true);
  });

  it.each([
    ['archive', removeThread],
    ['delete', removeDeletedThread],
    ['detach', (id: string) => dropThreadsForDetachedBackend([id])],
  ] as const)('drops pane signals on %s after a restart of just the thread registry', async (_, drop) => {
    const id = 'open';
    const pane = await buildPane(makeThread({ id }));
    await restartSidebarStores('threads');
    expect(isThreadOpen(id)).toBe(true);
    expect(pane.isShowingThread(id)).toBe(true);
    drop(id);
    expect(isThreadOpen(id)).toBe(false);
    expect(pane.isShowingThread(id)).toBe(false);
  });

  it('binds companions at pane creation and keeps teardown available after release', () => {
    setMainPaneLayoutForTest();
    const pane = createPane('main');
    pane.setShowPlanSidebar(true);
    expect(pane.showPlanSidebar).toBe(true);
    wireAppStores()();
    expect(() => createPane('second')).toThrow('Thread pane companions are not wired');
    pane.clear();
    expect(pane.showPlanSidebar).toBe(false);

    wireAppStores();
    expect(createPane('second').paneId).toBe('second');
  });

  it('releases and reinstalls agent scope cleanup with the app', () => {
    const id = 'source';
    createPane(id);
    agentStateForPane(id, 'thread').setScope('launch', 'review');
    wireAppStores()();
    destroyPane(id);
    expect(agentScopeForPane(id, 'thread')?.scopeItemId).toBe('launch');

    wireAppStores();
    createPane(id);
    destroyPane(id);
    expect(agentScopeForPane(id, 'thread')).toBeNull();
  });

  it('releases and reinstalls deletion cleanup for panes and resend markers', async () => {
    const id = 'deleted';
    const pane = await buildPane(makeThread({ id }));
    const cut = { threadId: id, userItemId: 'anchor', turnIndex: 0, draftPendingResend: true, historyEpoch: 1, historyRev: 1 };
    applyUserMessageReverted(cut);
    wireAppStores()();
    removeDeletedThread(id);
    expect(pane.isShowingThread(id)).toBe(true);
    expect(consumeResendRevertMarker(id, cut.userItemId)).toBe(true);

    wireAppStores();
    applyUserMessageReverted(cut);
    expect(consumeResendRevertMarker(id, cut.userItemId)).toBe(false);
    const next = { ...cut, historyRev: 2 };
    applyUserMessageReverted(next);
    await restartSidebarStores('threads');
    removeDeletedThread(id);
    expect(pane.isShowingThread(id)).toBe(false);
    expect(consumeResendRevertMarker(id, cut.userItemId)).toBe(false);
    applyUserMessageReverted(next);
    expect(consumeResendRevertMarker(id, cut.userItemId)).toBe(true);
  });

  it('invalidates resend markers and applied revisions when their computer detaches', () => {
    stageBackend({ id: 'laptop' });
    const id = 'remote';
    noteThread(id, 'laptop');
    const cut = { threadId: id, userItemId: 'anchor', turnIndex: 0, draftPendingResend: true, historyEpoch: 1, historyRev: 1 };
    applyUserMessageReverted(cut);
    detachBackend('laptop');
    expect(consumeResendRevertMarker(id, cut.userItemId)).toBe(false);
    applyUserMessageReverted(cut);
    expect(consumeResendRevertMarker(id, cut.userItemId)).toBe(true);
  });

  it('installs nothing more when called again and returns the same release', () => {
    const release = wireAppStores();
    expect(wireAppStores()).toBe(release);
    // A module's own wiring is the same installation the root holds.
    const workflows = wireWorkflowsOverlay();
    expect(wireWorkflowsOverlay()).toBe(workflows);
  });

  it('uninstalls every bridge on its release, and installs them again on the next call', () => {
    const release = wireAppStores();
    release();
    expect(openingAToolClosesSettings()).toBe(false);
    expect(deletingAProjectClearsTheFilter('released')).toBe(false);
    // The release is spent: a second call changes nothing.
    release();

    const again = wireAppStores();
    expect(again).not.toBe(release);
    expect(openingAToolClosesSettings()).toBe(true);
    expect(deletingAProjectClearsTheFilter('rewired')).toBe(true);
  });

  it('is installed afresh by the reset between tests, after a test released it', async () => {
    wireAppStores()();
    expect(await resetRegistry.reset()).toEqual([]);
    expect(openingAToolClosesSettings()).toBe(true);
    expect(deletingAProjectClearsTheFilter('reset')).toBe(true);
  });
});
