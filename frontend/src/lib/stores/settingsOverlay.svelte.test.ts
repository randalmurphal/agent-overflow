import { beforeEach, describe, expect, it } from 'vitest';
import {
  closeSettingsOverlay,
  getChosenSettingsComputer,
  getSettingsComputer,
  getSettingsSection,
  isSettingsOpen,
  openSettingsOverlay,
  openTrackerBoardsSettings,
  requestedTrackerBoardsProject,
  setSettingsComputer,
  takeRequestedTrackerBoardsProject,
} from './settingsOverlay.svelte';
import { applySettingsSnapshot } from './settings.svelte';
import { makeSettings } from '../../test/helpers/settings';

describe('the Boards deep link', () => {
  beforeEach(() => {
    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: true }));
  });

  it('opens Boards on the project’s computer and holds the project until the page takes it', () => {
    openTrackerBoardsSettings('p9', 'laptop');
    expect(isSettingsOpen()).toBe(true);
    expect(getSettingsSection()).toBe('tracker-boards');
    expect(getSettingsComputer()).toBe('laptop');
    expect(requestedTrackerBoardsProject()).toBe('p9');
    takeRequestedTrackerBoardsProject();
    expect(requestedTrackerBoardsProject()).toBeNull();
  });

  it('is forgotten by any other open, so a later visit keeps its own choice', () => {
    openTrackerBoardsSettings('p9', 'laptop');
    openSettingsOverlay('tracker-boards');
    expect(requestedTrackerBoardsProject()).toBeNull();
  });

  it('falls back to the default page when issueTrackersEnabled is off', () => {
    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: false }));
    openSettingsOverlay('tracker-boards');
    expect(getSettingsSection()).toBe('theme');
  });
});

describe('the chosen computer', () => {
  it('keeps the last named computer when a later open names none, until Settings closes', () => {
    openSettingsOverlay('theme', 'laptop');
    expect(getChosenSettingsComputer()).toBe('laptop');
    setSettingsComputer('desk');
    openSettingsOverlay('remote');
    expect(getSettingsComputer()).toBeNull();
    expect(getChosenSettingsComputer()).toBe('desk');
    openSettingsOverlay('theme', 'laptop');
    expect(getChosenSettingsComputer()).toBe('laptop');
    closeSettingsOverlay();
    openSettingsOverlay('theme');
    expect(getChosenSettingsComputer()).toBeNull();
  });
});
