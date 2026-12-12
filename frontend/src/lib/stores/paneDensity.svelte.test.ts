import { beforeEach, describe, expect, it } from 'vitest';
import { setBindingMock } from '../../test/mocks/bindings-app';
import {
  CUSTOM_MIN_PANE_WIDTH_MAX_PX,
  CUSTOM_MIN_PANE_WIDTH_MIN_PX,
  DEFAULT_CUSTOM_MIN_PANE_WIDTH_PX,
  getCustomMinPaneWidth,
  getMinPaneWidth,
  getPaneDensityMode,
  setCustomMinPaneWidth,
  setPaneDensityMode,
  wirePaneDensity,
} from './paneDensity.svelte';
import {
  averagePaneWidthPx,
  getPaneLayoutItems,
  setPaneLayoutItemsForTest,
} from './paneLayout.svelte';
import { setPaneHostWidth } from './layoutMetrics.svelte';
import { getSettings, loadSettings } from './settings.svelte';
import { readFrontendValue, writeFrontendValue } from './frontendStorage';
import { makeSettings } from '../../test/helpers/settings';

// Boot installs the wiring once; a test reinstalls it to boot again.
function rebootWiring(): void {
  wirePaneDensity()();
  wirePaneDensity();
}

describe('paneDensity store', () => {
  beforeEach(() => {
    setBindingMock('UpdateSettings', async (patch: unknown) => ({
      ...makeSettings(),
      ...(patch as Partial<ReturnType<typeof makeSettings>>),
    }));
  });

  it('defaults to compact', () => {
    expect(getPaneDensityMode()).toBe('compact');
    expect(getCustomMinPaneWidth()).toBe(DEFAULT_CUSTOM_MIN_PANE_WIDTH_PX);
    expect(getMinPaneWidth()).toBe(560);
  });

  it('persists selected density through the settings store', async () => {
    await setPaneDensityMode('spacious');

    expect(getPaneDensityMode()).toBe('spacious');
    expect(getMinPaneWidth()).toBe(1400);
  });

  it('uses pane density loaded from persisted settings', async () => {
    setBindingMock('GetSettings', async () => makeSettings({ paneDensity: 'spacious' }));

    await loadSettings();

    expect(getPaneDensityMode()).toBe('spacious');
    expect(getMinPaneWidth()).toBe(1400);
  });

  it('supports custom min-width as a client preference with bounds clamping, remembered across preset switches', async () => {
    await setCustomMinPaneWidth(480);
    expect(getPaneDensityMode()).toBe('custom');
    expect(getMinPaneWidth()).toBe(480);
    expect(getSettings().paneDensityCustomPx).toBe(480);

    await setCustomMinPaneWidth(100);
    expect(getMinPaneWidth()).toBe(CUSTOM_MIN_PANE_WIDTH_MIN_PX);

    await setCustomMinPaneWidth(9999);
    expect(getMinPaneWidth()).toBe(CUSTOM_MIN_PANE_WIDTH_MAX_PX);

    await setCustomMinPaneWidth(540);
    await setPaneDensityMode('compact');
    expect(getMinPaneWidth()).toBe(560);

    // Re-selecting custom recalls the saved 540px value.
    await setPaneDensityMode('custom');
    expect(getMinPaneWidth()).toBe(540);
  });

  it('adopts a legacy localStorage custom width once and removes the record', () => {
    writeFrontendValue('pane-density-custom', { active: true, widthPx: 500 });
    rebootWiring();
    expect(getPaneDensityMode()).toBe('custom');
    expect(getMinPaneWidth()).toBe(500);
    expect(readFrontendValue('pane-density-custom')).toBeNull();
  });

  it('adopts an inactive legacy width without changing the chosen preset', async () => {
    await setPaneDensityMode('comfortable');
    writeFrontendValue('pane-density-custom', { active: false, widthPx: 620 });
    rebootWiring();
    expect(getPaneDensityMode()).toBe('comfortable');
    expect(getCustomMinPaneWidth()).toBe(620);
    expect(readFrontendValue('pane-density-custom')).toBeNull();
  });

  it('syncs preset min-width updates from another window via storage events', async () => {
    // Lowering a preset from another window via preferences storage re-anchors panes too.
    await setPaneDensityMode('spacious');
    setPaneLayoutItemsForTest([
      { id: 'a', paneId: 'a', kind: 'thread', widthPx: 1400 },
      { id: 'b', paneId: 'b', kind: 'thread', widthPx: 1400 },
    ]);
    writeFrontendValue('preferences', { paneDensity: 'compact' });
    window.dispatchEvent(new StorageEvent('storage', {
      key: 'agent-overflow:frontend:preferences',
      storageArea: localStorage,
    }));
    expect(getMinPaneWidth()).toBe(560);
    expect(getPaneLayoutItems().map((item) => item.widthPx)).toEqual([560, 560]);
  });

  it('re-anchors panes when lowering min-width without shrinking widened panes in an overflowing strip', () => {
    // New panes use the active custom min-width when the layout is empty.
    void setCustomMinPaneWidth(540);
    expect(averagePaneWidthPx()).toBe(540);

    // Three default 560px panes in a 1640px host (overflowing) lower to 540px.
    void setPaneDensityMode('compact');
    setPaneHostWidth(1640);
    setPaneLayoutItemsForTest([
      { id: 'a', paneId: 'a', kind: 'thread', widthPx: 560 },
      { id: 'b', paneId: 'b', kind: 'thread', widthPx: 560 },
      { id: 'c', paneId: 'c', kind: 'thread', widthPx: 560 },
    ]);
    void setPaneDensityMode('custom');
    expect(getPaneLayoutItems().map((item) => item.widthPx)).toEqual([540, 540, 540]);

    // Mixed overflowing layout: only panes at/below prevMin shrink; widened panes keep their widths.
    void setPaneDensityMode('compact');
    setPaneLayoutItemsForTest([
      { id: 'a', paneId: 'a', kind: 'thread', widthPx: 560 },
      { id: 'b', paneId: 'b', kind: 'thread', widthPx: 560 },
      { id: 'c', paneId: 'c', kind: 'thread', widthPx: 900 },
      { id: 'd', paneId: 'd', kind: 'thread', widthPx: 900 },
    ]);
    void setPaneDensityMode('custom');
    expect(getPaneLayoutItems().map((item) => item.widthPx)).toEqual([540, 540, 900, 900]);

    // Fitting layout scales proportionally when anchored at the previous minimum.
    setPaneHostWidth(1920);
    setPaneLayoutItemsForTest([
      { id: 'a', paneId: 'a', kind: 'thread', widthPx: 810 },
      { id: 'b', paneId: 'b', kind: 'thread', widthPx: 540 },
    ]);
    void setCustomMinPaneWidth(480);
    expect(getPaneLayoutItems().map((item) => item.widthPx)).toEqual([720, 480]);

    // Deliberately widened panes (> prevMin) are not shrunk.
    setPaneLayoutItemsForTest([
      { id: 'a', paneId: 'a', kind: 'thread', widthPx: 1200 },
      { id: 'b', paneId: 'b', kind: 'thread', widthPx: 1200 },
    ]);
    void setCustomMinPaneWidth(420);
    expect(getPaneLayoutItems().map((item) => item.widthPx)).toEqual([1200, 1200]);
  });
});
