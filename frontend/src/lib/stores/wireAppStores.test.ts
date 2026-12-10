import { describe, expect, it } from 'vitest';
import { resetRegistry } from '../../test/resetRegistry';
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
