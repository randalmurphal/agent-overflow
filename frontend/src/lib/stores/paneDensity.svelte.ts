import { getSettings, updateSetting, updateSettingsPatch } from './settings.svelte';
import { onFrontendValueChanged, readFrontendValue, removeFrontendValue } from './frontendStorage';
import {
  CUSTOM_MIN_PANE_WIDTH_MAX_PX,
  CUSTOM_MIN_PANE_WIDTH_MIN_PX,
  DEFAULT_CUSTOM_MIN_PANE_WIDTH_PX,
  PANE_DENSITY_MIN_WIDTHS,
  clampCustomMinPaneWidth,
} from '../utils/paneWidths';
import { createStore } from '../utils/store.svelte';
import type { PaneDensityMode } from '../types/settings';

export type { PaneDensityMode };
export {
  CUSTOM_MIN_PANE_WIDTH_MAX_PX,
  CUSTOM_MIN_PANE_WIDTH_MIN_PX,
  DEFAULT_CUSTOM_MIN_PANE_WIDTH_PX,
  PANE_DENSITY_MIN_WIDTHS,
};

// Pane density and its custom width are client preferences
// (`paneDensity`, `paneDensityCustomPx`), so they survive a native
// relaunch with the rest of them.
const DEFAULT_PANE_DENSITY: PaneDensityMode = 'compact';
const PREFERENCES_STORAGE_KEY = 'preferences';
// The custom width once lived in its own localStorage record, which a
// native relaunch (a new webview origin) loses.
//ao:compat-expire v0.1.2
const LEGACY_CUSTOM_STORAGE_KEY = 'pane-density-custom';

type MinPaneWidthListener = (prev: number, next: number) => void;

const store = createStore();
const lastMin = store.value(() => getMinPaneWidth());
const listeners = store.registry(new Set<MinPaneWidthListener>());

function syncMinPaneWidth(prev = lastMin.current): void {
  const next = getMinPaneWidth();
  lastMin.current = next;
  if (prev === next) return;
  for (const listener of listeners) listener(prev, next);
}

/**
 * Moves a legacy custom width into the client preferences once: the width
 * always, and the mode when the legacy record had it active. The record
 * is removed after, so a later choice is never overwritten by it.
 */
//ao:compat-expire v0.1.2
function adoptLegacyCustomWidth(): void {
  const raw = readFrontendValue(LEGACY_CUSTOM_STORAGE_KEY);
  if (raw === null) return;
  if (typeof raw === 'object' && !Array.isArray(raw)) {
    const record = raw as Record<string, unknown>;
    if (typeof record.widthPx === 'number') {
      void updateSettingsPatch({
        paneDensityCustomPx: clampCustomMinPaneWidth(record.widthPx),
        ...(record.active === true ? { paneDensity: 'custom' as const } : {}),
      });
    }
  }
  removeFrontendValue(LEGACY_CUSTOM_STORAGE_KEY);
}

const wiring = store.wiring((life) => {
  if (typeof window === 'undefined') {
    lastMin.current = getMinPaneWidth();
    return;
  }
  adoptLegacyCustomWidth();
  lastMin.current = getMinPaneWidth();
  life.add(onFrontendValueChanged(PREFERENCES_STORAGE_KEY, () => {
    syncMinPaneWidth();
  }));
});

export function wirePaneDensity(): () => void {
  return wiring();
}

export function onMinPaneWidthChange(listener: MinPaneWidthListener): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

export function getPaneDensityMode(): PaneDensityMode {
  // Validate against the known modes, not just null/undefined: a corrupt
  // persisted value would otherwise flow through as an undefined min width
  // ("min-width:undefinedpx", silently dropped) instead of falling back.
  const mode = getSettings().paneDensity;
  return mode === 'custom' || (mode != null && mode in PANE_DENSITY_MIN_WIDTHS) ? mode : DEFAULT_PANE_DENSITY;
}

export function getCustomMinPaneWidth(): number {
  return clampCustomMinPaneWidth(getSettings().paneDensityCustomPx);
}

export function getMinPaneWidth(): number {
  const mode = getPaneDensityMode();
  return mode === 'custom' ? getCustomMinPaneWidth() : PANE_DENSITY_MIN_WIDTHS[mode];
}

export async function setPaneDensityMode(mode: PaneDensityMode): Promise<void> {
  if (mode === getPaneDensityMode()) return;
  const prev = getMinPaneWidth();
  const write = updateSetting('paneDensity', mode);
  syncMinPaneWidth(prev);
  await write;
}

/** Sets the custom width and selects it. */
export async function setCustomMinPaneWidth(widthPx: number): Promise<void> {
  const clamped = clampCustomMinPaneWidth(widthPx);
  if (getPaneDensityMode() === 'custom' && getCustomMinPaneWidth() === clamped) return;
  const prev = getMinPaneWidth();
  const write = updateSettingsPatch({ paneDensity: 'custom', paneDensityCustomPx: clamped });
  syncMinPaneWidth(prev);
  await write;
}
